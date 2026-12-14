package check

import (
	"strings"
	"testing"
)

func TestParseVet(t *testing.T) {
	out := `{
	"x/sub": {
		"copylocks": [
			{"posn": "/m/sub/s.go:5:10", "end": "/m/sub/s.go:5:20", "message": "F passes lock by value: sync.Mutex"}
		]
	}
}
{
	"x": {
		"printf": [
			{"posn": "/m/main.go:5:27", "message": "bad format"},
			{"posn": "C:/m/win.go:7:2", "message": "drive letter"}
		]
	}
}
`
	diags, err := parseVet(strings.NewReader(out), "/m")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"sub/s.go:5: F passes lock by value: sync.Mutex (copylocks)", "main.go:5: bad format (printf)", "C:/m/win.go:7: drive letter (printf)"}
	if len(diags) != len(want) {
		t.Fatalf("got %d diagnostics: %v", len(diags), diags)
	}
	for i, d := range diags {
		if d.String() != want[i] || d.Code != CodeVet || d.Tags[1] == "" {
			t.Errorf("diag %d = %+v, want %q", i, d, want[i])
		}
	}
	if _, err := parseVet(strings.NewReader(`{"x": {"printf": {"error": "boom"}}}`), "/m"); err == nil || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("analyzer error: %v", err)
	}
}

func TestVetRealModule(t *testing.T) {
	dir := setupTempModule(t, map[string]string{
		"main.go": "package main\n\nimport \"fmt\"\n\nfunc main() { fmt.Printf(\"%d\\n\", \"s\") }\n",
	})
	diags, err := Vet(t.Context(), dir, "./...")
	if err != nil {
		t.Fatal(err)
	}
	if len(diags) != 1 || diags[0].File != "main.go" || diags[0].Line != 5 || diags[0].Tags[1] != "printf" {
		t.Fatalf("diags = %+v", diags)
	}
}
