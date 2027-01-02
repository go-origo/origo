package drive

import (
	"os"
	"path/filepath"
	"testing"
)

// copyAndDelete deletes the source only when sameEntry is false without an error.
func TestSameEntry(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"a", "b"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(name), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	for _, tc := range []struct {
		name, from, to string
		same, wantErr  bool
	}{
		{"same file", "a", "a", true, false},
		{"different files", "a", "b", false, false},
		{"source already gone", "gone", "a", false, false},
		{"destination gone", "a", "gone", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			same, err := sameEntry(root, tc.from, tc.to)
			if same != tc.same || (err != nil) != tc.wantErr {
				t.Errorf("sameEntry = %v, %v, want %v, error %v", same, err, tc.same, tc.wantErr)
			}
		})
	}
	// Any other failure leaves it unknown.
	if err := root.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := sameEntry(root, "a", "b"); err == nil {
		t.Error("sameEntry on a closed root succeeded")
	}
}
