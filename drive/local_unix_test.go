//go:build unix

package drive

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// unknownLinks is the information of a file system that has no link count.
type unknownLinks struct{ fs.FileInfo }

func (unknownLinks) Sys() any { return nil }

func TestSingleLink(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	s, err := NewLocalStore(root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	lstat := func(name string) fs.FileInfo {
		t.Helper()
		fi, err := os.Lstat(filepath.Join(root, name))
		if err != nil {
			t.Fatal(err)
		}
		return fi
	}
	if err := s.Put(ctx, "a", strings.NewReader("data"), PutOptions{}); err != nil {
		t.Fatal(err)
	}

	before := lstat("a")
	if !singleLink(before) {
		t.Error("singleLink of a new file = false")
	}
	if singleLink(unknownLinks{before}) {
		t.Error("singleLink with an unknown link count = true")
	}
	if err := s.move(ctx, "a", "b", 0); err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(before, lstat("b")) {
		t.Error("a file with one link was copied, not renamed")
	}

	if err := os.Link(filepath.Join(root, "b"), filepath.Join(root, "c")); err != nil {
		t.Skipf("link: %v", err)
	}
	if singleLink(lstat("b")) {
		t.Error("singleLink of a file with two links = true")
	}
}
