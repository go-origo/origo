package drive

import (
	"context"
	"crypto/rand"
	"errors"
	"io"
	"io/fs"
	"os"
	"path"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"
)

// LocalStore is a local filesystem Store sandboxed to rootDir via os.Root
// with atomic temp-file renames.
type LocalStore struct {
	rootDir string

	mu   sync.Mutex
	root *os.Root
}

// NewLocalStore returns a LocalStore rooted at rootDir. Directories are created
// lazily on first I/O. Close releases the underlying os.Root handle.
func NewLocalStore(rootDir string) (*LocalStore, error) {
	if rootDir == "" {
		return nil, errors.New("local driver requires Root")
	}
	return &LocalStore{rootDir: rootDir}, nil
}

func openLocal(rootDir string) (*LocalStore, error) {
	return NewLocalStore(rootDir)
}

// ensureRoot lazily creates rootDir and opens an os.Root handle on first I/O
// so startup and inspection commands (such as route:list) never touch the disk.
func (l *LocalStore) ensureRoot() (*os.Root, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.root != nil {
		return l.root, nil
	}
	if err := os.MkdirAll(l.rootDir, 0o750); err != nil { //nolint:gosec // G703: rootDir is operator configuration (DRIVE_ROOT / Config.Root)
		return nil, err
	}
	r, err := os.OpenRoot(l.rootDir)
	if err != nil {
		return nil, err
	}
	l.root = r
	return r, nil
}

// Close releases the underlying os.Root handle.
func (l *LocalStore) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.root == nil {
		return nil
	}
	err := l.root.Close()
	l.root = nil
	return err
}

func filePerm(vis Visibility) fs.FileMode {
	if vis == Public {
		return 0o644
	}
	return 0o600
}

func dirPerm(vis Visibility) fs.FileMode {
	if vis == Public {
		return 0o755
	}
	return 0o700
}

func visibilityFromMode(mode fs.FileMode) Visibility {
	if mode.Perm()&0o004 != 0 {
		return Public
	}
	return Private
}

// Put writes r atomically into rootDir using a sibling temporary file and Rename.
func (l *LocalStore) Put(ctx context.Context, p string, r io.Reader, opts PutOptions) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	root, err := l.ensureRoot()
	if err != nil {
		return fail(nil, "", "put", p, "open storage root", err)
	}
	vis := opts.Visibility
	if vis == "" {
		vis = Private
	}
	dir := path.Dir(p)
	if dir != "." {
		if err := root.MkdirAll(dir, dirPerm(vis)); err != nil {
			return fail(nil, "", "put", p, "create parent directory", err)
		}
	}
	tmpName := tempName(dir)
	f, err := root.OpenFile(tmpName, os.O_WRONLY|os.O_CREATE|os.O_EXCL, filePerm(vis))
	if err != nil {
		return fail(nil, "", "put", p, "create temp file", err)
	}
	cleanup := func() {
		_ = f.Close()
		_ = root.Remove(tmpName)
	}

	src := r
	if opts.MaxBytes > 0 {
		src = io.LimitReader(r, opts.MaxBytes+1)
	}
	n, err := io.Copy(f, src)
	if err != nil {
		cleanup()
		return fail(nil, "", "put", p, "write file", err)
	}
	if opts.MaxBytes > 0 && n > opts.MaxBytes {
		cleanup()
		return fail(ErrFileTooLarge, "", "put", p, "file exceeds maximum allowed bytes", nil)
	}
	if err := ctx.Err(); err != nil {
		cleanup()
		return err
	}
	if err := f.Chmod(filePerm(vis)); err != nil {
		cleanup()
		return fail(nil, "", "put", p, "set file permissions", err)
	}
	if err := f.Close(); err != nil {
		_ = root.Remove(tmpName)
		return fail(nil, "", "put", p, "close file", err)
	}
	if err := root.Rename(tmpName, p); err != nil {
		_ = root.Remove(tmpName)
		return fail(nil, "", "put", p, "commit file", err)
	}
	return nil
}

// missing reports whether err, from opening a file of an os.Root, means that the
// disk has no such file: nothing is there, a parent of it is a file, the system
// cannot have the name, or a symbolic link leaves the root. The last is the only
// error that carries no errno.
func missing(err error) bool {
	errno, ok := errors.AsType[syscall.Errno](err)
	if !ok {
		return !errors.Is(err, fs.ErrClosed)
	}
	return errors.Is(err, fs.ErrNotExist) || errno == syscall.ENOTDIR || errno == syscall.ENAMETOOLONG || errno == syscall.EILSEQ
}

// Open implements Store.
func (l *LocalStore) Open(ctx context.Context, p string) (io.ReadCloser, FileInfo, error) {
	if err := ctx.Err(); err != nil {
		return nil, FileInfo{}, err
	}
	root, err := l.ensureRoot()
	if err != nil {
		return nil, FileInfo{}, fail(nil, "", "open", p, "open storage root", err)
	}
	f, err := root.Open(p)
	if err != nil {
		if missing(err) {
			return nil, FileInfo{}, fail(ErrNotFound, "", "open", p, "", err)
		}
		return nil, FileInfo{}, fail(nil, "", "open", p, "open file", err)
	}
	fi, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, FileInfo{}, fail(nil, "", "open", p, "stat file", err)
	}
	if !fi.Mode().IsRegular() {
		_ = f.Close()
		return nil, FileInfo{}, fail(ErrNotFound, "", "open", p, "path is not a regular file", nil)
	}
	var sample [512]byte
	n, readErr := f.Read(sample[:])
	if readErr != nil && !errors.Is(readErr, io.EOF) {
		_ = f.Close()
		return nil, FileInfo{}, fail(nil, "", "open", p, "sniff file", readErr)
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		_ = f.Close()
		return nil, FileInfo{}, fail(nil, "", "open", p, "rewind file", err)
	}
	info := FileInfo{
		Path:        p,
		Size:        fi.Size(),
		ContentType: detectMIME(p, sample[:n]),
		ModTime:     fi.ModTime().UTC(),
		Visibility:  visibilityFromMode(fi.Mode()),
	}
	return f, info, nil
}

// Stat implements Store.
func (l *LocalStore) Stat(ctx context.Context, p string) (FileInfo, error) {
	if err := ctx.Err(); err != nil {
		return FileInfo{}, err
	}
	root, err := l.ensureRoot()
	if err != nil {
		return FileInfo{}, fail(nil, "", "stat", p, "open storage root", err)
	}
	f, err := root.Open(p)
	if err != nil {
		if missing(err) {
			return FileInfo{}, fail(ErrNotFound, "", "stat", p, "", err)
		}
		return FileInfo{}, fail(nil, "", "stat", p, "stat file", err)
	}
	defer func() { _ = f.Close() }()
	fi, err := f.Stat()
	if err != nil {
		return FileInfo{}, fail(nil, "", "stat", p, "stat file", err)
	}
	if !fi.Mode().IsRegular() {
		return FileInfo{}, fail(ErrNotFound, "", "stat", p, "path is not a regular file", nil)
	}
	var sample [512]byte
	n, readErr := f.Read(sample[:])
	if readErr != nil && !errors.Is(readErr, io.EOF) {
		return FileInfo{}, fail(nil, "", "stat", p, "sniff file", readErr)
	}
	return FileInfo{
		Path:        p,
		Size:        fi.Size(),
		ContentType: detectMIME(p, sample[:n]),
		ModTime:     fi.ModTime().UTC(),
		Visibility:  visibilityFromMode(fi.Mode()),
	}, nil
}

// Delete implements Store. Deleting a missing path succeeds silently.
func (l *LocalStore) Delete(ctx context.Context, p string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	root, err := l.ensureRoot()
	if err != nil {
		return fail(nil, "", "delete", p, "open storage root", err)
	}
	if err := root.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fail(nil, "", "delete", p, "remove file", err)
	}
	return nil
}

func tempName(dir string) string {
	name := ".origo-tmp-" + strings.ToLower(rand.Text())
	if dir != "." {
		return dir + "/" + name
	}
	return name
}

// move renames from to to within the storage root when from is a regular file
// known to have a single link, and then refreshes to's ModTime. It copies and
// deletes from instead for symbolic links, for cross-device moves, and for files
// with other hard links or an unknown link count (always the case outside Unix):
// renamed, such a file would go on sharing its permissions with the other links.
// As with Put, LocalStore derives ContentType from the destination path extension
// and content rather than storing it separately.
func (l *LocalStore) move(ctx context.Context, from, to string, maxBytes int64) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	root, err := l.ensureRoot()
	if err != nil {
		return fail(nil, "", "move", from, "open storage root", err)
	}
	fi, err := root.Lstat(from)
	if err != nil {
		if missing(err) {
			return fail(ErrNotFound, "", "move", from, "", err)
		}
		return fail(nil, "", "move", from, "stat file", err)
	}
	if fi.Mode().Type() == fs.ModeSymlink {
		return l.copyAndDelete(ctx, from, to, maxBytes)
	}
	if !fi.Mode().IsRegular() {
		return fail(ErrNotFound, "", "move", from, "path is not a regular file", nil)
	}
	if maxBytes > 0 && fi.Size() > maxBytes {
		return fail(ErrFileTooLarge, "", "move", from, "file exceeds maximum allowed bytes", nil)
	}
	if !singleLink(fi) {
		return l.copyAndDelete(ctx, from, to, maxBytes)
	}
	if dir := path.Dir(to); dir != "." {
		if err := root.MkdirAll(dir, dirPerm(visibilityFromMode(fi.Mode()))); err != nil {
			return fail(nil, "", "move", to, "create parent directory", err)
		}
	}
	if from != to {
		if dstInfo, err := root.Lstat(to); err == nil && os.SameFile(fi, dstInfo) {
			if err := l.moveSameFile(root, fi, from, to); err != nil {
				return err
			}
			return l.refreshModTime(ctx, root, to, maxBytes)
		}
	}
	if err := root.Rename(from, to); err != nil {
		if errors.Is(err, syscall.EXDEV) {
			return l.copyAndDelete(ctx, from, to, maxBytes)
		}
		if _, lerr := root.Lstat(from); lerr != nil && missing(lerr) {
			return fail(ErrNotFound, "", "move", from, "", err)
		}
		return fail(nil, "", "move", to, "rename file", err)
	}
	return l.refreshModTime(ctx, root, to, maxBytes)
}

// moveSameFile handles from != to when both paths resolve to the same inode: on
// Unix Rename is a no-op for distinct hard links, leaving from behind, while on
// a case-insensitive file system both names may refer to the same directory entry.
func (l *LocalStore) moveSameFile(root *os.Root, srcInfo fs.FileInfo, from, to string) error {
	tmp := tempName(path.Dir(from))
	if err := root.Rename(from, tmp); err != nil {
		if _, lerr := root.Lstat(from); lerr != nil && missing(lerr) {
			return fail(ErrNotFound, "", "move", from, "", err)
		}
		return fail(nil, "", "move", to, "rename file", err)
	}
	if dstInfo, err := root.Lstat(to); err == nil && os.SameFile(srcInfo, dstInfo) {
		if err := root.Remove(tmp); err != nil {
			_ = root.Rename(tmp, from)
			return fail(nil, "", "move", from, "remove file", err)
		}
		return nil
	}
	if err := root.Rename(tmp, to); err != nil {
		_ = root.Rename(tmp, from)
		return fail(nil, "", "move", to, "rename file", err)
	}
	return nil
}

// refreshModTime updates to's ModTime so caches and conditional requests see a
// newly written file. Only the owner may set times; if Chtimes fails, rewrite to
// in place via a sibling temp file without deleting it.
func (l *LocalStore) refreshModTime(ctx context.Context, root *os.Root, to string, maxBytes int64) error {
	if err := root.Chtimes(to, time.Time{}, time.Now()); err != nil {
		if missing(err) {
			return nil
		}
		return copyFile(ctx, l, to, to, maxBytes)
	}
	return nil
}

// copyAndDelete moves from by writing to as a new file. Both paths may name one
// directory entry, through a linked directory or on a case-insensitive file
// system: the copy has then replaced from, and deleting it would lose the file.
func (l *LocalStore) copyAndDelete(ctx context.Context, from, to string, maxBytes int64) error {
	if err := copyFile(ctx, l, from, to, maxBytes); err != nil {
		return err
	}
	root, err := l.ensureRoot()
	if err != nil {
		return fail(nil, "", "move", from, "open storage root", err)
	}
	same, err := sameEntry(root, from, to)
	if err != nil {
		return fail(nil, "", "move", from, "compare source and destination", err)
	}
	if same {
		return nil
	}
	return l.Delete(ctx, from)
}

// sameEntry reports whether from and to, just written, name one file. An error
// means that it is not known, and from must not be deleted.
func sameEntry(root *os.Root, from, to string) (bool, error) {
	src, err := root.Lstat(from)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil // Already gone, which Delete accepts.
	}
	if err != nil {
		return false, err
	}
	dst, err := root.Lstat(to)
	if err != nil {
		return false, err
	}
	return os.SameFile(src, dst), nil
}

// List implements Store.
func (l *LocalStore) List(ctx context.Context, prefix string, recursive bool) ([]FileInfo, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	root, err := l.ensureRoot()
	if err != nil {
		return nil, fail(nil, "", "list", prefix, "open storage root", err)
	}
	start := "."
	if prefix != "" {
		start = prefix
	}
	fsys := root.FS()
	if _, err := fs.Stat(fsys, start); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, fail(nil, "", "list", prefix, "stat prefix", err)
	}
	var out []FileInfo
	err = fs.WalkDir(fsys, start, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if d.IsDir() {
			if !recursive && p != start {
				return fs.SkipDir
			}
			return nil
		}
		if strings.HasPrefix(d.Name(), ".origo-tmp-") {
			return nil
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		out = append(out, FileInfo{
			Path:        p,
			Size:        fi.Size(),
			ContentType: guessMIMEByExt(p),
			ModTime:     fi.ModTime().UTC(),
			Visibility:  visibilityFromMode(fi.Mode()),
		})
		return nil
	})
	if err != nil {
		return nil, fail(nil, "", "list", prefix, "walk directory", err)
	}
	slices.SortFunc(out, func(a, b FileInfo) int { return strings.Compare(a.Path, b.Path) })
	return out, nil
}

// SetVisibility implements Store.
func (l *LocalStore) SetVisibility(ctx context.Context, p string, vis Visibility) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	root, err := l.ensureRoot()
	if err != nil {
		return fail(nil, "", "visibility", p, "open storage root", err)
	}
	if err := root.Chmod(p, filePerm(vis)); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return fail(ErrNotFound, "", "visibility", p, "", err)
		}
		return fail(nil, "", "visibility", p, "chmod file", err)
	}
	return nil
}
