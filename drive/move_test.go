package drive_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/drive"
)

// inApp runs f in a command of an app whose drive module has the configuration c.
func inApp(tb testing.TB, c drive.Config, f func(ctx context.Context)) {
	tb.Helper()
	var cmd *core.Command[core.NoInput, core.NoOutput]
	app, err := origo.New(origo.Options[core.App]{
		Env:       origo.NewEnv(nil),
		Configure: func(cfg *origo.Config, _ *origo.Env) { *origo.Section[drive.Config](cfg) = c },
		Register: func(a *core.App) {
			cmd = a.Command(func(ctx context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
				f(ctx)
				return core.NoOutput{}, nil
			})
		},
	})
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() { _ = app.Close(context.Background()) })
	if _, err := cmd.Call(tb.Context(), core.NoInput{}); err != nil {
		tb.Fatal(err)
	}
}

// relocations runs f on the built-in fast-path stores and on wrappers that force
// the generic Open/Put/Delete path, which must behave alike.
func relocations(t *testing.T, f func(t *testing.T, ctx context.Context)) {
	t.Helper()
	local := func(t *testing.T) drive.Store {
		s, err := drive.NewLocalStore(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = s.Close() })
		return s
	}
	memory := func(*testing.T) drive.Store { return drive.NewMemoryStore() }
	plain := func(open func(*testing.T) drive.Store) func(*testing.T) drive.Store {
		return func(t *testing.T) drive.Store { return struct{ drive.Store }{open(t)} }
	}
	for _, tc := range []struct {
		name string
		open func(*testing.T) drive.Store
	}{
		{"local", local}, {"memory", memory}, {"local by copy", plain(local)}, {"memory by copy", plain(memory)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inApp(t, drive.Config{Store: tc.open(t), MaxFileBytes: 100}, func(ctx context.Context) { f(t, ctx) })
		})
	}
}

func mustPut(t *testing.T, ctx context.Context, path, data string, opts ...drive.PutOption) {
	t.Helper()
	if err := drive.Put(ctx, path, []byte(data), opts...); err != nil {
		t.Fatal(err)
	}
}

// wantFile requires path to hold data, or to be missing when data is empty.
func wantFile(t *testing.T, ctx context.Context, path, data string) {
	t.Helper()
	got, err := drive.Get(ctx, path)
	if data == "" {
		if !errors.Is(err, drive.ErrNotFound) {
			t.Errorf("Get(%q) = %q, %v, want ErrNotFound", path, got, err)
		}
		return
	}
	if err != nil || string(got) != data {
		t.Errorf("Get(%q) = %q, %v, want %q", path, got, err, data)
	}
}

func TestMoveAndCopy(t *testing.T) {
	for _, tc := range []struct {
		name string
		op   func(ctx context.Context, from, to string) error
		left string // what stays at from
	}{{"Move", drive.Move, ""}, {"Copy", drive.Copy, "new"}} {
		t.Run(tc.name, func(t *testing.T) {
			relocations(t, func(t *testing.T, ctx context.Context) {
				mustPut(t, ctx, "file.txt", "old contents")
				for _, to := range []string{"out/b/c/file.txt", "file.txt"} { // a new directory, an existing file
					mustPut(t, ctx, "in/a/file.txt", "new", drive.WithVisibility(drive.Public))
					if err := tc.op(ctx, "in/a/file.txt", to); err != nil {
						t.Fatal(err)
					}
					wantFile(t, ctx, "in/a/file.txt", tc.left)
					wantFile(t, ctx, to, "new")
					info, err := drive.Stat(ctx, to)
					if err != nil || info.Path != to || info.Size != 3 || info.ContentType != "text/plain" || info.Visibility != drive.Public {
						t.Errorf("Stat(%q) = %+v, %v", to, info, err)
					}
				}
				// A change to one file must not reach the other.
				mustPut(t, ctx, "in/a/file.txt", "changed")
				wantFile(t, ctx, "file.txt", "new")
			})
		})
	}
}

func TestMoveAndCopyFailures(t *testing.T) {
	relocations(t, func(t *testing.T, ctx context.Context) {
		mustPut(t, ctx, "dir/file", "data")
		mustPut(t, ctx, "target", "kept")
		canceled, cancel := context.WithCancel(ctx)
		cancel()
		for name, op := range map[string]func(ctx context.Context, from, to string) error{"Move": drive.Move, "Copy": drive.Copy} {
			for _, from := range []string{"absent", "absent/file", "dir", "dir/file/below"} {
				if err := op(ctx, from, "target"); !errors.Is(err, drive.ErrNotFound) || !errors.Is(err, fs.ErrNotExist) {
					t.Errorf("%s(%q) = %v, want ErrNotFound", name, from, err)
				}
			}
			if err := op(canceled, "dir/file", "target"); !errors.Is(err, context.Canceled) {
				t.Errorf("%s with a canceled context = %v", name, err)
			}
			if err := op(ctx, "../dir/file", "target"); !errors.Is(err, drive.ErrInvalidPath) {
				t.Errorf("%s out of the disk = %v", name, err)
			}
		}
		if err := drive.Move(ctx, "dir/file", "dir/file"); err != nil {
			t.Errorf("Move to the same path = %v", err)
		}
		wantFile(t, ctx, "dir/file", "data")
		wantFile(t, ctx, "target", "kept")
	})
}

func TestMoveAndCopyKeepTheSizeLimit(t *testing.T) {
	for _, tc := range []struct {
		name string
		open func(*testing.T) (drive.Store, string)
	}{
		{"memory", func(*testing.T) (drive.Store, string) { return drive.NewMemoryStore(), "" }},
		{"local", func(t *testing.T) (drive.Store, string) {
			root := t.TempDir()
			s, err := drive.NewLocalStore(root)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = s.Close() })
			return s, root
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, root := tc.open(t)
			inApp(t, drive.Config{Store: store, MaxFileBytes: 4}, func(ctx context.Context) {
				if err := store.Put(ctx, "big", bytes.NewReader(make([]byte, 5)), drive.PutOptions{}); err != nil {
					t.Fatal(err)
				}
				if err := drive.Move(ctx, "big", "b"); !errors.Is(err, drive.ErrFileTooLarge) {
					t.Errorf("Move = %v, want ErrFileTooLarge", err)
				}
				if err := drive.Copy(ctx, "big", "b"); !errors.Is(err, drive.ErrFileTooLarge) {
					t.Errorf("Copy = %v, want ErrFileTooLarge", err)
				}
				wantFile(t, ctx, "b", "")
				if root != "" {
					if err := os.Symlink("big", filepath.Join(root, "big-link")); err == nil {
						if err := drive.Move(ctx, "big-link", "b"); !errors.Is(err, drive.ErrFileTooLarge) {
							t.Errorf("Move symlink = %v, want ErrFileTooLarge", err)
						}
						if _, err := os.Lstat(filepath.Join(root, "big-link")); err != nil {
							t.Errorf("oversized symlink move removed source: %v", err)
						}
						wantFile(t, ctx, "b", "")
					}
				}
			})
		})
	}
}

type trackingStore struct {
	*drive.MemoryStore
	puts    int
	deletes int
}

func (s *trackingStore) Put(ctx context.Context, p string, r io.Reader, opts drive.PutOptions) error {
	s.puts++
	return s.MemoryStore.Put(ctx, p, r, opts)
}

func (s *trackingStore) Delete(ctx context.Context, p string) error {
	s.deletes++
	return s.MemoryStore.Delete(ctx, p)
}

func TestEmbeddedStoreOverridesNotBypassed(t *testing.T) {
	ts := &trackingStore{MemoryStore: drive.NewMemoryStore()}
	inApp(t, drive.Config{Store: ts}, func(ctx context.Context) {
		mustPut(t, ctx, "a", "hello")
		if err := drive.Copy(ctx, "a", "b"); err != nil {
			t.Fatal(err)
		}
		if err := drive.Move(ctx, "a", "c"); err != nil {
			t.Fatal(err)
		}
		if ts.puts != 3 || ts.deletes != 1 {
			t.Errorf("puts=%d deletes=%d, want puts=3 deletes=1", ts.puts, ts.deletes)
		}
		wantFile(t, ctx, "a", "")
		wantFile(t, ctx, "b", "hello")
		wantFile(t, ctx, "c", "hello")
	})
}

func TestLocalMove(t *testing.T) {
	root := t.TempDir()
	s, err := drive.NewLocalStore(root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	lstat := func(t *testing.T, path string) fs.FileInfo {
		t.Helper()
		fi, err := os.Lstat(filepath.Join(root, path))
		if err != nil {
			t.Fatal(err)
		}
		return fi
	}

	inApp(t, drive.Config{Store: s}, func(ctx context.Context) {
		t.Run("moves a file", func(t *testing.T) {
			data := bytes.Repeat([]byte("a"), 4096)
			if err := drive.Put(ctx, "file", data, drive.WithVisibility(drive.Public)); err != nil {
				t.Fatal(err)
			}
			old := time.Now().Add(-time.Hour).Truncate(time.Second)
			if err := os.Chtimes(filepath.Join(root, "file"), old, old); err != nil {
				t.Fatal(err)
			}
			if err := drive.Move(ctx, "file", "new/dir/file"); err != nil {
				t.Fatal(err)
			}
			after := lstat(t, "new/dir/file")
			if after.Size() != int64(len(data)) {
				t.Errorf("Size = %d, want %d", after.Size(), len(data))
			}
			// ETag and Last-Modified of the served file come from its time.
			if time.Since(after.ModTime()) > time.Minute {
				t.Errorf("ModTime = %v, want that of the move", after.ModTime())
			}
			if info, err := drive.Stat(ctx, "new/dir/file"); err != nil || info.Visibility != drive.Public {
				t.Errorf("Stat = %+v, %v", info, err)
			}
		})

		t.Run("fails on a directory or below a file without changing ModTime", func(t *testing.T) {
			mustPut(t, ctx, "src", "data")
			old := time.Now().Add(-time.Hour).Truncate(time.Second)
			if err := os.Chtimes(filepath.Join(root, "src"), old, old); err != nil {
				t.Fatal(err)
			}
			mustPut(t, ctx, "taken/child", "child")
			for _, to := range []string{"taken", "taken/child/file"} {
				if err := drive.Move(ctx, "src", to); err == nil || errors.Is(err, drive.ErrNotFound) {
					t.Errorf("Move to %q = %v", to, err)
				}
			}
			after := lstat(t, "src")
			if !after.Mode().IsRegular() || !lstat(t, "taken/child").Mode().IsRegular() {
				t.Error("a failed move changed the disk")
			}
			if !after.ModTime().Equal(old) {
				t.Errorf("failed move changed ModTime to %v, want %v", after.ModTime(), old)
			}
			if err := drive.Move(ctx, "absent", "created/file"); !errors.Is(err, drive.ErrNotFound) {
				t.Errorf("Move of a missing file = %v", err)
			}
			if _, err := os.Lstat(filepath.Join(root, "created")); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("a missing file left a directory: %v", err)
			}
		})

		t.Run("preserves independent permissions for multiply linked sources", func(t *testing.T) {
			mustPut(t, ctx, "priv-a", "secret", drive.WithVisibility(drive.Private))
			if err := os.Link(filepath.Join(root, "priv-a"), filepath.Join(root, "priv-b")); err != nil {
				t.Skipf("link: %v", err)
			}
			if err := drive.Move(ctx, "priv-a", "priv-c"); err != nil {
				t.Fatal(err)
			}
			if err := drive.SetVisibility(ctx, "priv-c", drive.Public); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Lstat(filepath.Join(root, "priv-a")); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("source still exists: %v", err)
			}
			wantFile(t, ctx, "priv-b", "secret")
			wantFile(t, ctx, "priv-c", "secret")
			if os.SameFile(lstat(t, "priv-b"), lstat(t, "priv-c")) {
				t.Error("moved file still shares inode with remaining hard link")
			}
			if info, err := drive.Stat(ctx, "priv-b"); err != nil || info.Visibility != drive.Private {
				t.Errorf("Stat(priv-b) = %+v, %v, want Private", info, err)
			}
			if info, err := drive.Stat(ctx, "priv-c"); err != nil || info.Visibility != drive.Public {
				t.Errorf("Stat(priv-c) = %+v, %v, want Public", info, err)
			}
		})

		t.Run("removes source when moving between hard links to the same inode", func(t *testing.T) {
			mustPut(t, ctx, "link-a", "linked", drive.WithVisibility(drive.Public))
			old := time.Now().Add(-time.Hour).Truncate(time.Second)
			if err := os.Chtimes(filepath.Join(root, "link-a"), old, old); err != nil {
				t.Fatal(err)
			}
			if err := os.Link(filepath.Join(root, "link-a"), filepath.Join(root, "link-b")); err != nil {
				t.Skipf("link: %v", err)
			}
			if err := drive.Move(ctx, "link-a", "link-b"); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Lstat(filepath.Join(root, "link-a")); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("hard-link source still exists: %v", err)
			}
			wantFile(t, ctx, "link-b", "linked")
			after := lstat(t, "link-b")
			if after.ModTime().Equal(old) || time.Since(after.ModTime()) > time.Minute {
				t.Errorf("ModTime = %v, want refreshed time", after.ModTime())
			}
			if info, err := drive.Stat(ctx, "link-b"); err != nil || info.Visibility != drive.Public {
				t.Errorf("Stat = %+v, %v", info, err)
			}
		})

		// Deleting the source after a copy would delete the destination.
		t.Run("keeps a file whose two paths name the same entry", func(t *testing.T) {
			mustPut(t, ctx, "real/one", "one link")
			mustPut(t, ctx, "real/two", "two links")
			if err := os.Link(filepath.Join(root, "real/two"), filepath.Join(root, "two-link")); err != nil {
				t.Skipf("link: %v", err)
			}
			if err := os.Symlink("real", filepath.Join(root, "alias")); err != nil {
				t.Skipf("symlink: %v", err)
			}
			for name, data := range map[string]string{"one": "one link", "two": "two links"} {
				if err := drive.Move(ctx, "real/"+name, "alias/"+name); err != nil {
					t.Fatal(err)
				}
				wantFile(t, ctx, "alias/"+name, data)
			}
			wantFile(t, ctx, "two-link", "two links")
			if os.SameFile(lstat(t, "alias/two"), lstat(t, "two-link")) {
				t.Error("moved file still shares inode with the other hard link")
			}
		})

		// Renamed, a relative link would point elsewhere.
		t.Run("copies what a symbolic link points to", func(t *testing.T) {
			mustPut(t, ctx, "links/real", "data")
			outside := filepath.Join(t.TempDir(), "secret")
			if err := os.WriteFile(outside, []byte("secret"), 0o600); err != nil {
				t.Fatal(err)
			}
			for name, target := range map[string]string{"inside": "real", "escape": outside} {
				if err := os.Symlink(target, filepath.Join(root, "links", name)); err != nil {
					t.Skipf("symlink: %v", err)
				}
			}
			if err := drive.Move(ctx, "links/inside", "moved"); err != nil {
				t.Fatal(err)
			}
			wantFile(t, ctx, "moved", "data")
			if !lstat(t, "moved").Mode().IsRegular() {
				t.Error("moved is not a regular file")
			}
			if _, err := os.Lstat(filepath.Join(root, "links/inside")); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("the link is still there: %v", err)
			}
			if err := drive.Move(ctx, "links/escape", "stolen"); !errors.Is(err, drive.ErrNotFound) {
				t.Errorf("Move of a link out of the root = %v, want ErrNotFound", err)
			}
		})
	})
}
