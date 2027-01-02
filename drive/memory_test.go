package drive

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"
)

func TestMemoryMoveAndCopyShareTheData(t *testing.T) {
	ctx := t.Context()
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	s := newMemoryStore(func(context.Context) time.Time { return now })
	if err := s.Put(ctx, "a", bytes.NewReader([]byte("shared")), PutOptions{ContentType: "video/mp4", Visibility: Public}); err != nil {
		t.Fatal(err)
	}
	put := s.files["a"]
	now = now.Add(time.Hour)
	check := func(path string) {
		t.Helper()
		f := s.files[path]
		if len(f.data) != len(put.data) || &f.data[0] != &put.data[0] {
			t.Errorf("the data of %q was copied", path)
		}
		if f.contentType != "video/mp4" || f.visibility != Public || !f.modTime.Equal(now) {
			t.Errorf("%q = %s %s %v", path, f.contentType, f.visibility, f.modTime)
		}
	}
	if err := s.copy(ctx, "a", "b", 3); !errors.Is(err, ErrFileTooLarge) {
		t.Fatalf("copy over maxBytes = %v, want ErrFileTooLarge", err)
	}
	if err := s.move(ctx, "a", "b", 3); !errors.Is(err, ErrFileTooLarge) {
		t.Fatalf("move over maxBytes = %v, want ErrFileTooLarge", err)
	}
	if err := s.copy(ctx, "a", "b", 0); err != nil {
		t.Fatal(err)
	}
	check("b")
	if f := s.files["a"]; !f.modTime.Equal(put.modTime) {
		t.Errorf("copy changed the time of its source to %v", f.modTime)
	}
	if err := s.move(ctx, "a", "c", 0); err != nil {
		t.Fatal(err)
	}
	check("c")
	if err := s.move(ctx, "c", "c", 0); err != nil {
		t.Fatal(err)
	}
	check("c")
	if len(s.files) != 2 {
		t.Errorf("%d files, want b and c", len(s.files))
	}
}
