// Package scaffold writes the files that origo new and origo make:* generate.
//
// A generator builds a Plan, the whole set of files it would create, before it
// touches the filesystem. Write checks every path first and creates nothing if
// one already exists or leaves the root, then creates each file exclusively, so
// a generator never overwrites a file, and removes what it created if a later
// file fails. Print is the --dry-run: it lists the files and writes none.
//
// Register edits existing files, for --register: it plans the registrations a
// generator prints as its next step, such as the line in routes.Register, as
// edits of the files that hold them. NewAdd plans the edits of a Recipe, for
// origo add. Write applies them
// after the creates, each through a temporary file renamed into place, refuses
// a file that changed since it was planned, and restores every edited file if
// a later step fails.
package scaffold

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"go/format"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
)

// File is one file of a Plan, at a slash-separated path relative to the root.
type File struct {
	Path string
	Body []byte
	Mode fs.FileMode // 0o644 when zero
}

// Plan is the set of files a generator creates.
type Plan struct {
	Files []File
	// Next is printed once the files exist, such as the code to register.
	Next string
	// Registrations are the entries Next asks to add to existing files; Register
	// turns them into Edits.
	Registrations []Registration
	// Edits are the existing files Write rewrites, planned by Register.
	Edits []Edit
	// After is the part of Next that still applies once Register added the
	// registrations, such as how to run the generated test.
	After string
	// Manual holds what the plan could not add to the app's files, each with the reason
	// and the lines to add by hand.
	Manual []string
	// Run lists the arguments of the go commands that complete the plan.
	Run [][]string
}

// Add adds a file. A .go body is formatted with go/format, so a template that
// produces invalid Go fails here rather than in the user's build.
func (p *Plan) Add(name string, body []byte) error {
	if strings.HasSuffix(name, ".go") {
		formatted, err := format.Source(body)
		if err != nil {
			return fmt.Errorf("scaffold: generated %s is not valid Go: %w", name, err)
		}
		body = formatted
	}
	p.Files = append(p.Files, File{Path: name, Body: body})
	return nil
}

// Check reports every file of p that cannot be created under root: a path that
// is absolute or leaves root, a duplicate, a file that already exists, or a
// directory on the way that is a file or a link.
func (p *Plan) Check(root string) error {
	var errs []error
	seen := map[string]bool{}
	for _, f := range p.Files {
		if err := validPath(f.Path); err != nil {
			errs = append(errs, err)
			continue
		}
		if seen[f.Path] {
			errs = append(errs, fmt.Errorf("%s: generated twice", f.Path))
			continue
		}
		seen[f.Path] = true
		if err := free(root, f.Path); err != nil {
			errs = append(errs, err)
		}
	}
	for _, e := range p.Edits {
		if err := validPath(e.Path); err != nil {
			errs = append(errs, err)
			continue
		}
		if seen[e.Path] {
			errs = append(errs, fmt.Errorf("%s: generated and edited", e.Path))
			continue
		}
		seen[e.Path] = true
		if err := editable(root, e); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// editable reports whether e can be applied under root: every directory on the
// way is a real directory and the file a regular one, never a link, whose
// content is still the one e was planned from.
func editable(root string, e Edit) error {
	dir := root
	for part := range strings.SplitSeq(e.Path, "/") {
		dir = filepath.Join(dir, part)
		info, err := os.Lstat(dir)
		if err != nil {
			return fmt.Errorf("%s: %w", e.Path, err)
		}
		if info.Mode()&fs.ModeSymlink != 0 {
			return fmt.Errorf("%s: %s is a link", e.Path, filepath.ToSlash(rel(root, dir)))
		}
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("%s: not a regular file", e.Path)
	}
	b, err := os.ReadFile(dir) //nolint:gosec // G304: a source file of the user's project, under the module root
	if err != nil {
		return err
	}
	if !bytes.Equal(b, e.Before) {
		return fmt.Errorf("%s: changed since the registration was planned", e.Path)
	}
	return nil
}

func validPath(name string) error {
	if name == "" || path.IsAbs(name) || filepath.IsAbs(name) || strings.Contains(name, `\`) ||
		path.Clean(name) != name || name == ".." || strings.HasPrefix(name, "../") {
		return fmt.Errorf("%q: not a clean relative path", name)
	}
	return nil
}

// free reports whether name can be created under root: each existing parent is a
// real directory, never a link, and name itself does not exist.
func free(root, name string) error {
	parts := strings.Split(name, "/")
	dir := root
	for _, part := range parts[:len(parts)-1] {
		dir = filepath.Join(dir, part)
		info, err := os.Lstat(dir)
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if !info.IsDir() {
			return fmt.Errorf("%s: %s is not a directory", name, filepath.ToSlash(rel(root, dir)))
		}
	}
	switch _, err := os.Lstat(filepath.Join(root, filepath.FromSlash(name))); {
	case err == nil:
		return fmt.Errorf("%s: already exists", name)
	case !errors.Is(err, fs.ErrNotExist):
		return err
	}
	return nil
}

func rel(root, p string) string {
	if r, err := filepath.Rel(root, p); err == nil {
		return r
	}
	return p
}

// Print writes what Write would create, without creating anything.
func (p *Plan) Print(w io.Writer) {
	for _, f := range p.sorted() {
		_, _ = fmt.Fprintf(w, "create %s\n", f.Path)
	}
	for _, e := range p.Edits {
		_, _ = fmt.Fprintf(w, "update %s\n", e.Path)
		for _, l := range e.Lines {
			for line := range strings.Lines(l) {
				_, _ = fmt.Fprintf(w, "    %s\n", strings.TrimSpace(line))
			}
		}
	}
}

// Write creates the files of p under root, which it creates if needed. Nothing is
// written if Check fails; if a file fails later, the files and directories
// already created are removed.
func (p *Plan) Write(root string) error {
	if err := p.Check(root); err != nil {
		return err
	}
	var created []string // files and directories, in creation order
	undo := func() {
		for _, name := range slices.Backward(created) {
			_ = os.Remove(name)
		}
	}
	for _, f := range p.sorted() {
		full := filepath.Join(root, filepath.FromSlash(f.Path))
		dirs, err := mkdirs(filepath.Dir(full))
		created = append(created, dirs...)
		if err == nil {
			err = create(full, f.Body, cmp.Or(f.Mode, 0o644))
		}
		if err != nil {
			undo()
			return fmt.Errorf("%s: %w", f.Path, err)
		}
		created = append(created, full)
	}
	var edited []Edit
	for _, e := range p.Edits {
		err := editable(root, e)
		if err == nil {
			err = replace(filepath.Join(root, filepath.FromSlash(e.Path)), e.After)
		}
		if err != nil {
			for _, done := range slices.Backward(edited) {
				_ = replace(filepath.Join(root, filepath.FromSlash(done.Path)), done.Before)
			}
			undo()
			return fmt.Errorf("%s: %w", e.Path, err)
		}
		edited = append(edited, e)
	}
	return nil
}

// replace writes body over name through a temporary file in its directory,
// renamed into place, so a failure leaves name as it was. It keeps the mode.
func replace(name string, body []byte) error {
	info, err := os.Stat(name)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(name), "."+filepath.Base(name)+".*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	err = writeFile(f, body)
	if err == nil {
		err = f.Chmod(info.Mode().Perm())
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp, name)
	}
	if err != nil {
		_ = os.Remove(tmp)
	}
	return err
}

// mkdirs creates dir and the parents it lacks, and returns those it created.
func mkdirs(dir string) ([]string, error) {
	var missing []string
	for d := dir; ; d = filepath.Dir(d) {
		if _, err := os.Lstat(d); err == nil {
			break
		} else if !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
		missing = append(missing, d)
		if filepath.Dir(d) == d {
			break
		}
	}
	var created []string
	for _, d := range slices.Backward(missing) {
		if err := os.Mkdir(d, 0o750); err != nil {
			return created, err
		}
		created = append(created, d)
	}
	return created, nil
}

// writeFile is replaced by tests to fail a write half way.
var writeFile = func(f *os.File, body []byte) error {
	_, err := f.Write(body)
	return err
}

// create makes name with body, failing if it exists: O_EXCL also covers a file
// that appeared since Check.
func create(name string, body []byte, mode fs.FileMode) error {
	f, err := os.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode) //nolint:gosec // G302/G304: a source file of the user's project, in the directory they named
	if err != nil {
		return err
	}
	err = writeFile(f, body)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		_ = os.Remove(name)
	}
	return err
}

func (p *Plan) sorted() []File {
	return slices.SortedFunc(slices.Values(p.Files), func(a, b File) int { return strings.Compare(a.Path, b.Path) })
}
