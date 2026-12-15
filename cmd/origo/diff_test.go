package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDiff(t *testing.T) {
	dir := t.TempDir()
	write := func(name, body string) string {
		t.Helper()
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	const head = `{"schemaVersion": 1, "origo": "(devel)", "app": {}, "channels": ["http"], "modules": [], "events": [], "commands": [`
	base := write("base.json", head+`{"id": "x", "at": "a.go:1", "bindings": {"http": {"method": "POST", "address": "/todos"}}},
		{"id": "y", "at": "a.go:2", "bindings": {"http": {"method": "GET", "address": "/todos"}}}]}`)
	same := write("same.json", head+`{"id": "z", "at": "b.go:9", "bindings": {"http": {"method": "GET", "address": "/todos"}}},
		{"id": "x2", "at": "b.go:1", "bindings": {"http": {"method": "POST", "address": "/todos"}}}]}`)
	added := write("added.json", strings.TrimSuffix(head, "[")+`[{"id": "x", "at": "a.go:1", "bindings": {"http": {"method": "POST", "address": "/todos"}}},
		{"id": "y", "at": "a.go:2", "bindings": {"http": {"method": "GET", "address": "/todos"}}},
		{"id": "w", "at": "a.go:3", "bindings": {"http": {"method": "DELETE", "address": "/todos"}}}]}`)
	other := write("v2.json", `{"schemaVersion": 2}`)

	for _, tc := range []struct {
		args []string
		code int
		out  string
	}{
		{[]string{"diff", "--against", base, same}, 0, "no changes"},
		{[]string{"diff", "--against", base, added}, 0, "compatible:\n  http DELETE /todos: added"},
		{[]string{"diff", "--against", added, base}, 1, "breaking:\n  http DELETE /todos: removed"},
		{[]string{"diff", added, "--json", "--against", base}, 0, `"kind":"compatible"`},
		{[]string{"diff", "--against", other, base}, 2, "schemaVersion 2"},
		{[]string{"diff", "--against", filepath.Join(dir, "missing.json"), base}, 2, "missing.json"},
		{[]string{"diff", base}, 2, "usage: origo diff"},
		// Without a file, the app's own manifest:dump: POST /todos is still there, GET is not.
		{[]string{"diff", "--against", base}, 1, "http GET /todos: removed"},
	} {
		t.Run(strings.Join(tc.args[1:], " "), func(t *testing.T) {
			r := runFake(t, "", nil, tc.args...)
			if r.code != tc.code || !strings.Contains(r.stdout+r.stderr, tc.out) {
				t.Fatalf("exit %d, want %d with %q\nstdout: %s\nstderr: %s", r.code, tc.code, tc.out, r.stdout, r.stderr)
			}
		})
	}
}
