package drive

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
)

func TestLocalStore(t *testing.T) {
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "sub", "storage")
	s, err := openLocal(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("root created eagerly: %v", err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	})
	for _, p := range []string{"a.txt", "nested/b.txt"} {
		if err := s.Put(ctx, p, strings.NewReader("hello"), PutOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	rc, info, err := s.Open(ctx, "a.txt")
	if err != nil {
		t.Fatal(err)
	}
	b, err := io.ReadAll(rc)
	if err != nil {
		t.Fatal(err)
	}
	_ = rc.Close()
	if string(b) != "hello" || info.ContentType != "text/plain" || info.Size != 5 {
		t.Fatalf("open: %q %+v", b, info)
	}
	if info, err = s.Stat(ctx, "a.txt"); err != nil || info.Size != 5 {
		t.Fatalf("stat: %+v %v", info, err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".origo-tmp-hidden"), []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		recursive bool
		want      []string
	}{{false, []string{"a.txt"}}, {true, []string{"a.txt", "nested/b.txt"}}} {
		files, err := s.List(ctx, "", tc.recursive)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, f := range files {
			got = append(got, f.Path)
		}
		if !reflect.DeepEqual(got, tc.want) {
			t.Fatalf("list: %v", got)
		}
	}
	files, err := s.List(ctx, "missing", true)
	if err != nil || files != nil {
		t.Fatalf("missing: %v %v", files, err)
	}
	for _, tc := range []struct {
		v    Visibility
		mode os.FileMode
	}{{Public, 0644}, {Private, 0600}} {
		if err := s.SetVisibility(ctx, "a.txt", tc.v); err != nil {
			t.Fatal(err)
		}
		fi, err := os.Stat(filepath.Join(dir, "a.txt"))
		if err != nil || fi.Mode().Perm() != tc.mode {
			t.Fatalf("mode: %v %v", fi, err)
		}
	}
	if err := s.Delete(ctx, "a.txt"); err != nil {
		t.Fatal(err)
	}
	if err := s.Delete(ctx, "a.txt"); err != nil {
		t.Fatal(err)
	}
	if err := s.Put(ctx, "big", strings.NewReader("12345"), PutOptions{MaxBytes: 4}); !errors.Is(err, ErrFileTooLarge) {
		t.Fatalf("limit: %v", err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".origo-tmp-") && e.Name() != ".origo-tmp-hidden" {
			t.Fatalf("leftover: %s", e.Name())
		}
	}
}

func TestLocalSymlinkEscape(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	outside := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(outside, []byte("secret"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(dir, "link")); err != nil {
		t.Skipf("symlink: %v", err)
	}
	s, err := openLocal(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	if r, _, err := s.Open(ctx, "link"); err == nil {
		_ = r.Close()
		t.Fatal("open escaped root")
	}
	if _, err := s.Stat(ctx, "link"); err == nil {
		t.Fatal("stat escaped root")
	}
	// Rename over a symlink is safe: the external target must never change.
	_ = s.Put(ctx, "link", strings.NewReader("changed"), PutOptions{})
	b, err := os.ReadFile(outside)
	if err != nil || string(b) != "secret" {
		t.Fatalf("outside changed: %q %v", b, err)
	}
}

func TestLocalAtomicConcurrent(t *testing.T) {
	ctx := context.Background()
	s, err := openLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	a := bytes.Repeat([]byte("a"), 8192)
	b := bytes.Repeat([]byte("b"), 8192)
	if err := s.Put(ctx, "file", bytes.NewReader(a), PutOptions{}); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Go(func() {
			for j := 0; j < 100; j++ {
				if err := s.Put(ctx, "file", bytes.NewReader(b), PutOptions{}); err != nil {
					t.Error(err)
					return
				}
				r, _, err := s.Open(ctx, "file")
				if err != nil {
					t.Error(err)
					return
				}
				got, err := io.ReadAll(r)
				_ = r.Close()
				if err != nil || (!bytes.Equal(got, a) && !bytes.Equal(got, b)) {
					t.Errorf("partial read: %d %v", len(got), err)
					return
				}
			}
		})
	}
	wg.Wait()
}

func TestLocalStatSniffsMIME(t *testing.T) {
	ctx := context.Background()
	s, err := NewLocalStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	pngHeader := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 0, 0, 0, 13, 'I', 'H', 'D', 'R'}
	if err := s.Put(ctx, "pic.png", bytes.NewReader(pngHeader), PutOptions{Visibility: Public}); err != nil {
		t.Fatal(err)
	}
	fi, err := s.Stat(ctx, "pic.png")
	if err != nil {
		t.Fatal(err)
	}
	if fi.ContentType != "image/png" {
		t.Fatalf("Stat ContentType = %q, want image/png", fi.ContentType)
	}
	if fi.Visibility != Public {
		t.Fatalf("Stat Visibility = %q, want public", fi.Visibility)
	}
}

func TestLocalCopyAndDeleteSamePath(t *testing.T) {
	ctx := t.Context()
	s, err := NewLocalStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	if err := s.Put(ctx, "same", strings.NewReader("keep"), PutOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := s.copyAndDelete(ctx, "same", "same", 0); err != nil {
		t.Fatal(err)
	}
	r, _, err := s.Open(ctx, "same")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()
	got, err := io.ReadAll(r)
	if err != nil || string(got) != "keep" {
		t.Fatalf("same = %q, %v, want keep", got, err)
	}
}

func FuzzCleanPath(f *testing.F) {
	for _, s := range []string{"a/b", "../x", "", "x//y", "x\\y", "a\x00b"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, p string) {
		clean, err := cleanPath(p)
		if err != nil {
			return
		}
		if clean != p || len(p) < 1 || len(p) > 1024 || strings.HasPrefix(p, "/") || strings.HasSuffix(p, "/") {
			t.Fatalf("invalid accepted: %q", p)
		}
		for i := range len(p) {
			if p[i] < 32 || p[i] == 127 || p[i] == '\\' {
				t.Fatalf("invalid byte: %q", p)
			}
		}
		for _, seg := range strings.Split(p, "/") {
			if seg == "" || seg == "." || seg == ".." {
				t.Fatalf("invalid segment: %q", p)
			}
		}
		s := NewMemoryStore()
		ctx := context.Background()
		if err := s.Put(ctx, p, strings.NewReader("data"), PutOptions{}); err != nil {
			t.Fatal(err)
		}
		r, _, err := s.Open(ctx, p)
		if err != nil {
			t.Fatal(err)
		}
		got, err := io.ReadAll(r)
		_ = r.Close()
		if err != nil || string(got) != "data" {
			t.Fatalf("round trip: %q %v", got, err)
		}
	})
}
