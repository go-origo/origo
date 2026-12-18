//go:build unix

package drive

import (
	"bytes"
	"context"
	"syscall"
	"testing"
)

func TestLocalPublicVisibilityIgnoresUmask(t *testing.T) {
	prev := syscall.Umask(0o077)
	t.Cleanup(func() { syscall.Umask(prev) })

	s, err := NewLocalStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })

	ctx := context.Background()
	if err := s.Put(ctx, "pub.txt", bytes.NewReader([]byte("ok")), PutOptions{Visibility: Public}); err != nil {
		t.Fatal(err)
	}
	fi, err := s.Stat(ctx, "pub.txt")
	if err != nil {
		t.Fatal(err)
	}
	if fi.Visibility != Public {
		t.Fatalf("Visibility under umask 077 = %q, want public", fi.Visibility)
	}
}
