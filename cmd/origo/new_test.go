package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func runOrigo(t *testing.T, args ...string) (int, string, string) {
	t.Helper()
	var out, errOut bytes.Buffer
	code := run(context.Background(), args, env{stdin: strings.NewReader(""), stdout: &out, stderr: &errOut})
	return code, out.String(), errOut.String()
}

func TestNew(t *testing.T) {
	dir := t.TempDir()
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}

	code, out, errOut := runOrigo(t, "-C", dir, "new", "--dry-run", "demo", "--replace", root)
	if code != 0 || !strings.Contains(out, "create go.mod\n") || !strings.Contains(out, "create hello/greet_test.go\n") {
		t.Fatalf("dry run: exit %d:\n%s%s", code, out, errOut)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Fatal("--dry-run wrote files")
	}

	code, out, errOut = runOrigo(t, "-C", dir, "new", "--with=cli", "--module=example.com/demo", "--replace", root, "demo")
	if code != 0 || !strings.Contains(out, "Next:\n  cd demo\n") {
		t.Fatalf("new: exit %d:\n%s%s", code, out, errOut)
	}
	mod, err := os.ReadFile(filepath.Join(dir, "demo", "go.mod"))
	if err != nil || !strings.HasPrefix(string(mod), "module example.com/demo\n") {
		t.Fatalf("go.mod: %v\n%s", err, mod)
	}
	if code, _, errOut = runOrigo(t, "-C", dir, "new", "--replace", root, "demo"); code != 1 || !strings.Contains(errOut, "is not empty") {
		t.Fatalf("again: exit %d: %s", code, errOut)
	}

	for _, c := range []struct {
		args []string
		code int
		want string
	}{
		{[]string{"new"}, 2, "usage: origo new"},
		{[]string{"new", "a", "b"}, 2, "usage: origo new"},
		{[]string{"new", "--bogus", "x"}, 2, "not defined"},
		{[]string{"new", "x"}, 1, "--origo-version"}, // a test binary is a development build
		{[]string{"new", "--origo-version=v0.3.0", "--with=smtp", "x"}, 1, `unknown "smtp"`},
		{[]string{"new", "--replace", dir, "x"}, 1, "not a module"},
	} {
		code, _, errOut := runOrigo(t, append([]string{"-C", dir}, c.args...)...)
		if code != c.code || !strings.Contains(errOut, c.want) {
			t.Errorf("%v: exit %d, want %d with %q:\n%s", c.args, code, c.code, c.want, errOut)
		}
	}
	// "." is the directory origo runs in: the app takes its name.
	here := filepath.Join(dir, "here-app")
	if err := os.Mkdir(here, 0o750); err != nil {
		t.Fatal(err)
	}
	code, out, errOut = runOrigo(t, "-C", here, "new", "--replace", root, ".")
	if code != 0 || strings.Contains(out, "cd ") {
		t.Fatalf("new .: exit %d:\n%s%s", code, out, errOut)
	}
	if mod, _ := os.ReadFile(filepath.Join(here, "go.mod")); !strings.HasPrefix(string(mod), "module here-app\n") {
		t.Fatalf("new . go.mod:\n%s", mod)
	}

	if code, out, _ := runOrigo(t, "new", "-h"); code != 0 || out != "" {
		t.Errorf("-h: exit %d", code)
	}
}
