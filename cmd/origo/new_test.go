package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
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

func TestMakeCommand(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	sub := filepath.Join(dir, "deep")
	if err := os.Mkdir(sub, 0o750); err != nil {
		t.Fatal(err)
	}
	code, out, errOut := runOrigo(t, "-C", sub, "make:command", "--dry-run", "todos.Complete")
	if code != 0 || out != "create todos/complete.go\ncreate todos/complete_test.go\n" {
		t.Fatalf("dry run: exit %d:\n%s%s", code, out, errOut)
	}
	if _, err := os.Stat(filepath.Join(dir, "todos")); err == nil {
		t.Fatal("--dry-run wrote files")
	}
	// From a subdirectory, the package is relative to the module root.
	code, out, errOut = runOrigo(t, "-C", sub, "make:command", "todos.Complete", "--with=cli", "--summary=marks a todo as done")
	if code != 0 || !strings.Contains(out, `importing "example.com/x/todos"`) || !strings.Contains(out, `a.CLI("todos complete")`) {
		t.Fatalf("make: exit %d:\n%s%s", code, out, errOut)
	}
	body, err := os.ReadFile(filepath.Join(dir, "todos", "complete.go"))
	if err != nil || !strings.Contains(string(body), "// Complete marks a todo as done.") {
		t.Fatalf("complete.go: %v\n%s", err, body)
	}
	for _, c := range []struct {
		args []string
		code int
		want string
	}{
		{[]string{"make:command", "todos.Complete"}, 1, "already declares Complete"},
		{[]string{"make:command", "--dry-run", "todos.Complete"}, 1, "already declares Complete"},
		{[]string{"make:command"}, 2, "usage: origo make:command"},
		{[]string{"make:command", "todos.lower"}, 1, "exported Go function"},
	} {
		code, _, errOut := runOrigo(t, append([]string{"-C", dir}, c.args...)...)
		if code != c.code || !strings.Contains(errOut, c.want) {
			t.Errorf("%v: exit %d, want %d with %q:\n%s", c.args, code, c.code, c.want, errOut)
		}
	}
	if code, _, errOut := runOrigo(t, "-C", t.TempDir(), "make:command", "todos.X"); code != 1 || !strings.Contains(errOut, "not inside a Go module") {
		t.Errorf("outside a module: exit %d: %s", code, errOut)
	}
}

func TestMakeMigrationAndModel(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 12, 14, 10, 15, 0, 0, time.UTC)
	origo := func(args ...string) (int, string, string) {
		var out, errOut bytes.Buffer
		code := run(context.Background(), append([]string{"-C", dir}, args...), env{
			stdin: strings.NewReader(""), stdout: &out, stderr: &errOut,
			clock: func() time.Time { return at },
		})
		return code, out.String(), errOut.String()
	}
	code, out, errOut := origo("make:model", "--migration", "--factory", "--dry-run", "Post")
	if code != 0 || out != "create database/factories/post.go\ncreate database/migrations/2026_12_14_101500_create_posts_table.go\ncreate models/post.go\n" {
		t.Fatalf("dry run: exit %d:\n%s%s", code, out, errOut)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 1 {
		t.Fatal("--dry-run wrote files")
	}
	code, out, errOut = origo("make:model", "Post", "--migration", "--factory")
	if code != 0 || !strings.Contains(out, "model.Of[models.Post]()") || !strings.Contains(out, `{Name: "2026_12_14_101500_create_posts_table", Run: createPostsTable},`) {
		t.Fatalf("make:model: exit %d:\n%s%s", code, out, errOut)
	}
	// Same second: the next free one.
	code, out, errOut = origo("make:migration", "add_title_to_posts_table")
	if code != 0 || !strings.Contains(out, "create database/migrations/2026_12_14_101501_add_title_to_posts_table.go\n") {
		t.Fatalf("make:migration: exit %d:\n%s%s", code, out, errOut)
	}
	for _, c := range []struct {
		args []string
		code int
		want string
	}{
		{[]string{"make:model", "Post"}, 1, "models already declares Post"},
		{[]string{"make:model", "post"}, 1, "exported Go type"},
		{[]string{"make:model"}, 2, "usage: origo make:model"},
		{[]string{"make:migration", "Bad"}, 1, "lower snake case"},
		{[]string{"make:migration"}, 2, "usage: origo make:migration"},
	} {
		code, _, errOut := origo(c.args...)
		if code != c.code || !strings.Contains(errOut, c.want) {
			t.Errorf("%v: exit %d, want %d with %q:\n%s", c.args, code, c.code, c.want, errOut)
		}
	}
}

func TestMakeMore(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		args  []string
		files string
		next  string
	}{
		{[]string{"make:event", "--keyed", "todos.Completed"}, "create todos/completed.go\ncreate todos/completed_test.go\n", `"todos.completed/<key>"`},
		{[]string{"make:middleware", "auth.RequireAdmin"}, "create auth/require_admin.go\ncreate auth/require_admin_test.go\n", "a.With(auth.RequireAdmin)"},
		{[]string{"make:job", "--schedule=@daily", "todos.Purge"}, "create todos/purge.go\ncreate todos/purge_test.go\n", `a.Cron("@daily")`},
		{[]string{"make:module", "payments"}, "create payments/payments.go\ncreate payments/payments_test.go\n", "PAYMENTS_URL="},
	} {
		code, out, errOut := runOrigo(t, append([]string{"-C", dir, tc.args[0], "--dry-run"}, tc.args[1:]...)...)
		if code != 0 || out != tc.files {
			t.Fatalf("%v --dry-run: exit %d:\n%s%s", tc.args, code, out, errOut)
		}
		code, out, errOut = runOrigo(t, append([]string{"-C", dir}, tc.args...)...)
		if code != 0 || !strings.HasPrefix(out, tc.files) || !strings.Contains(out, tc.next) {
			t.Fatalf("%v: exit %d:\n%s%s", tc.args, code, out, errOut)
		}
		if code, _, errOut := runOrigo(t, append([]string{"-C", dir}, tc.args...)...); code != 1 || !strings.Contains(errOut, "already") {
			t.Fatalf("%v again: exit %d %s", tc.args, code, errOut)
		}
	}
	if code, _, errOut := runOrigo(t, "-C", dir, "make:job"); code != 2 || !strings.Contains(errOut, "usage: origo make:job") {
		t.Fatalf("no argument: exit %d %s", code, errOut)
	}
}

func TestMakeResourceOutsideDBApp(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, _, errOut := runOrigo(t, "-C", dir, "make:resource", "Post"); code != 1 || !strings.Contains(errOut, "origo new --with=db") {
		t.Fatalf("exit %d %s", code, errOut)
	}
	if code, _, errOut := runOrigo(t, "-C", dir, "make:resource", "--with=seeds", "Post"); code != 1 || !strings.Contains(errOut, "--with: unknown") {
		t.Fatalf("exit %d %s", code, errOut)
	}
	if code, _, errOut := runOrigo(t, "-C", dir, "make:resource"); code != 2 || !strings.Contains(errOut, "usage: origo make:resource") {
		t.Fatalf("exit %d %s", code, errOut)
	}
}

func TestMakeCommandRegister(t *testing.T) {
	dir := t.TempDir()
	routes := filepath.Join(dir, "routes")
	if err := os.MkdirAll(routes, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	src := "package routes\n\nimport (\n\t\"github.com/go-origo/origo/core\"\n)\n\nvar _ core.Doc\n\n// Register registers every command.\nfunc Register(a any) {\n}\n"
	if err := os.WriteFile(filepath.Join(routes, "routes.go"), []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}
	code, out, errOut := runOrigo(t, "-C", dir, "make:command", "--register", "--dry-run", "--with=cli", "todos.Complete")
	if code != 0 || !strings.Contains(out, "update routes/routes.go\n") || !strings.Contains(out, "Command(todos.Complete)") {
		t.Fatalf("dry run: exit %d:\n%s%s", code, out, errOut)
	}
	if b, _ := os.ReadFile(filepath.Join(routes, "routes.go")); string(b) != src {
		t.Fatal("--dry-run edited routes.go")
	}
	code, out, errOut = runOrigo(t, "-C", dir, "make:command", "--register", "--with=cli", "todos.Complete")
	if code != 0 || strings.Contains(out, "Register it in routes.Register") {
		t.Fatalf("make: exit %d:\n%s%s", code, out, errOut)
	}
	b, err := os.ReadFile(filepath.Join(routes, "routes.go"))
	if err != nil || !strings.Contains(string(b), `"example.com/x/todos"`) || !strings.Contains(string(b), "Command(todos.Complete)") {
		t.Fatalf("routes.go: %v\n%s", err, b)
	}
}
