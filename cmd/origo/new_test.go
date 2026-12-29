package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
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

	code, out, errOut = runOrigo(t, "-C", dir, "new", "--no-install", "--with=cli", "--module=example.com/demo", "--replace", root, "demo")
	if code != 0 || !strings.Contains(out, "Next:\n  cd demo\n  go mod tidy\n  origo dev\n") || strings.Contains(out, "\nrun ") {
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
		{[]string{"new", "--origo-version=v0.3.0", "--minimal", "--with=http", "x"}, 1, "--minimal and --with"},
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
	code, out, errOut = runOrigo(t, "-C", here, "new", "--no-install", "--minimal", "--replace", root, ".")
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

// TestNewInstalls runs the go commands of the app and makes it a repository.
func TestNewInstalls(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip(err)
	}
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	var ran []string
	var failure error
	origo := func(args ...string) (int, string, string) {
		var out, errOut bytes.Buffer
		ran = nil
		code := run(t.Context(), append([]string{"-C", dir, "new", "--replace", root}, args...), env{stdout: &out, stderr: &errOut,
			goTool: func(_ context.Context, at string, args []string, _ env) error {
				if at != filepath.Join(dir, "shop") && at != filepath.Join(dir, "shop", "greeter") {
					t.Errorf("go ran in %s", at)
				}
				ran = append(ran, args[0]+" "+args[1])
				return failure
			}})
		return code, out.String(), errOut.String()
	}
	code, out, errOut := origo("shop")
	if code != 0 || !slices.Equal(ran, []string{"mod edit", "mod tidy"}) || !strings.Contains(out, "create accounts/accounts.go\n") ||
		!strings.Contains(out, "\nrun git init\n") || !strings.Contains(out, "Next:\n  cd shop\n  origo dev --migrate\n  curl --json ") {
		t.Fatalf("exit %d, ran %q:\n%s%s", code, ran, out, errOut)
	}
	if out, err := exec.CommandContext(t.Context(), "git", "-C", filepath.Join(dir, "shop"), "check-ignore", ".env", "storage/app.db").CombinedOutput(); err != nil || string(out) != ".env\nstorage/app.db\n" {
		t.Errorf("git check-ignore: %v %s", err, out)
	}
	_, key, _ := strings.Cut(readTestFile(t, filepath.Join(dir, "shop", ".env")), "HASH_KEY=")
	key, _, _ = strings.Cut(key, "\n")
	if len(key) < 32 || strings.Contains(out+errOut, key) {
		t.Errorf("HASH_KEY has %d characters, or is printed", len(key))
	}

	// In a repository, and without the modules.
	failure = errors.New("exit status 1")
	code, out, errOut = origo("--minimal", "shop/greeter")
	if code != 1 || !slices.Equal(ran, []string{"mod tidy"}) || strings.Contains(out, "git init") || strings.Contains(out, "accounts") ||
		!strings.Contains(errOut, "origo new: go mod: exit status 1\nThe files are written") || !strings.Contains(out, "Next:\n  cd shop/greeter\n  go mod tidy\n  origo dev\n") {
		t.Fatalf("in a repository: exit %d, ran %q:\n%s%s", code, ran, out, errOut)
	}
}

// TestNewWithoutTheModules says which commands are left when the version lacks a module.
func TestNewWithoutTheModules(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the go command is a shell script")
	}
	bin, dir := t.TempDir(), t.TempDir()
	script := "#!/bin/sh\necho 'go: module github.com/go-origo/origo@v0.4.0 found, but does not contain package github.com/go-origo/origo/auth' >&2\nexit 1\n"
	if err := os.WriteFile(filepath.Join(bin, "go"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	code, out, errOut := runOrigo(t, "-C", dir, "new", "--origo-version=v0.4.0", "shop")
	_, next, _ := strings.Cut(out, "Next:\n")
	if code != 1 || !strings.Contains(errOut, "this version of origo lacks a module the app asks for") ||
		!strings.HasPrefix(next, "  cd shop\n  go get github.com/go-origo/origo/hash@v0.4.0 ") || !strings.Contains(next, "\n  go mod tidy\n  origo dev --migrate\n") {
		t.Fatalf("exit %d:\n%s%s", code, out, errOut)
	}
}

func readTestFile(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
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
	if code != 0 || !strings.Contains(out, `{Name: "2026_12_14_101500_create_posts_table", Run: createPostsTable},`) {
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
		{[]string{"make:job", "--schedule=@daily", "todos.Purge"}, "create todos/purge.go\ncreate todos/purge_test.go\n", `a.CRON("@daily")`},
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

func TestMakeTest(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, _, errOut := runOrigo(t, "-C", dir, "make:command", "todos.Complete"); code != 0 {
		t.Fatalf("make:command: exit %d %s", code, errOut)
	}
	if err := os.Remove(filepath.Join(dir, "todos", "complete_test.go")); err != nil {
		t.Fatal(err)
	}
	code, out, errOut := runOrigo(t, "-C", dir, "make:test", "--dry-run", "--channels=cli", "todos.Complete")
	if code != 0 || out != "create todos/complete_test.go\n" {
		t.Fatalf("dry run: exit %d:\n%s%s", code, out, errOut)
	}
	if _, err := os.Stat(filepath.Join(dir, "todos", "complete_test.go")); err == nil {
		t.Fatal("--dry-run wrote files")
	}
	code, out, errOut = runOrigo(t, "-C", dir, "make:test", "--channels=cli", "todos.Complete")
	if code != 0 || !strings.Contains(out, "go test ./todos -run TestComplete") {
		t.Fatalf("make:test: exit %d:\n%s%s", code, out, errOut)
	}
	body, err := os.ReadFile(filepath.Join(dir, "todos", "complete_test.go"))
	if err != nil || !strings.Contains(string(body), `a.CLI("todos complete")`) || strings.Contains(string(body), "web.Config") {
		t.Fatalf("complete_test.go: %v\n%s", err, body)
	}
	for _, c := range []struct {
		args []string
		code int
		want string
	}{
		{[]string{"make:test", "todos.Complete"}, 1, "already declares TestComplete"},
		{[]string{"make:test", "todos.Missing"}, 1, "declares no func Missing"},
		{[]string{"make:test", "--channels=ws", "todos.Complete"}, 1, `unknown "ws"`},
		{[]string{"make:test"}, 2, "usage: origo make:test"},
	} {
		code, _, errOut := runOrigo(t, append([]string{"-C", dir}, c.args...)...)
		if code != c.code || !strings.Contains(errOut, c.want) {
			t.Errorf("%v: exit %d, want %d with %q:\n%s", c.args, code, c.code, c.want, errOut)
		}
	}
}

func TestAdd(t *testing.T) {
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	parent := t.TempDir()
	if code, _, errOut := runOrigo(t, "-C", parent, "new", "--no-install", "--with=http,cli", "--module=example.com/demo", "--replace", root, "demo"); code != 0 {
		t.Fatalf("new: exit %d %s", code, errOut)
	}
	dir := filepath.Join(parent, "demo")
	read := func(name string) string {
		t.Helper()
		b, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(name)))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}

	bootstrap, example := read("bootstrap/bootstrap.go"), read(".env.example")
	code, out, errOut := runOrigo(t, "-C", dir, "add", "mail/ses", "--dry-run")
	for _, want := range []string{
		"update bootstrap/bootstrap.go\n", "_ \"github.com/go-origo/origo/mail/ses\" // MAIL_DRIVER=ses\n",
		"update .env.example\n", "# MAIL_DRIVER=ses\n", "run go mod edit -require=github.com/go-origo/origo/mail@", "run go mod tidy\n",
	} {
		if code != 0 || !strings.Contains(out, want) {
			t.Fatalf("dry run: exit %d, want %q:\n%s%s", code, want, out, errOut)
		}
	}
	if read("bootstrap/bootstrap.go") != bootstrap || read(".env.example") != example {
		t.Fatal("--dry-run changed the app")
	}

	code, out, errOut = runOrigo(t, "-C", dir, "add", "--no-install", "hash")
	if code != 0 || !strings.Contains(out, "Next:") || !strings.Contains(out, "  go mod tidy\n") {
		t.Fatalf("--no-install: exit %d:\n%s%s", code, out, errOut)
	}
	_, key, _ := strings.Cut(read(".env"), "HASH_KEY=")
	key, _, _ = strings.Cut(key, "\n")
	if len(key) < 32 || strings.Contains(out+errOut, key) {
		t.Fatalf("HASH_KEY has %d characters, or is printed", len(key))
	}

	var ran []string
	var failure error
	origo := func(args ...string) (int, string, string) {
		var out, errOut bytes.Buffer
		ran = nil
		code := run(t.Context(), append([]string{"-C", dir}, args...), env{stdout: &out, stderr: &errOut,
			goTool: func(_ context.Context, at string, args []string, _ env) error {
				if at != dir {
					t.Errorf("go ran in %s", at)
				}
				ran = append(ran, strings.Join(args, " "))
				return failure
			}})
		return code, out.String(), errOut.String()
	}
	code, out, errOut = origo("add", "ws", "mail/resend")
	if code != 0 || len(ran) != 2 || !strings.HasPrefix(ran[0], "mod edit ") || ran[1] != "mod tidy" || !strings.Contains(out, "run go mod tidy\n") {
		t.Fatalf("add: exit %d, ran %q:\n%s%s", code, ran, out, errOut)
	}
	if !strings.Contains(read("bootstrap/bootstrap.go"), "ws.New(") || !strings.Contains(read("bootstrap/bootstrap.go"), `"github.com/go-origo/origo/mail/resend"`) {
		t.Fatalf("add changed nothing:\n%s", out)
	}

	failure = errors.New("exit status 1")
	code, out, errOut = origo("add", "session/redis")
	if code != 1 || len(ran) != 1 || !strings.Contains(out, "\nNext:\n  go mod edit ") || !strings.Contains(out, "\n  go mod tidy\n") || !strings.Contains(errOut, "origo add: go mod: exit status 1\nThe files are written") {
		t.Fatalf("failing go command: exit %d, ran %q:\n%s", code, ran, errOut)
	}

	failure = nil
	edited := strings.Replace(read("bootstrap/bootstrap.go"), "Channels: []core.Channel{", "Channels: *&[]core.Channel{", 1)
	if err := os.WriteFile(filepath.Join(dir, "bootstrap", "bootstrap.go"), []byte(edited), 0o600); err != nil {
		t.Fatal(err)
	}
	code, out, errOut = origo("add", "mail/ses", "cron")
	if code != 1 || !strings.Contains(out, "By hand:") || !strings.Contains(out, "cron.New(") || !strings.Contains(errOut, "1 left to do by hand") || !strings.Contains(read("bootstrap/bootstrap.go"), "origo/mail/ses") {
		t.Fatalf("edited bootstrap: exit %d:\n%s%s", code, out, errOut)
	}

	for _, c := range []struct {
		args []string
		code int
		want string
	}{
		{[]string{"add"}, 2, "usage: origo add"},
		{[]string{"add", "smtp"}, 1, `unknown feature "smtp"`},
	} {
		code, _, errOut := runOrigo(t, append([]string{"-C", dir}, c.args...)...)
		if code != c.code || !strings.Contains(errOut, c.want) {
			t.Errorf("%v: exit %d, want %d with %q:\n%s", c.args, code, c.code, c.want, errOut)
		}
	}
	if err := os.WriteFile(filepath.Join(parent, "go.mod"), []byte("module example.com/plain\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, _, errOut := runOrigo(t, "-C", parent, "add", "http"); code != 1 || !strings.Contains(errOut, "laid out by origo new") {
		t.Errorf("outside an app: exit %d %s", code, errOut)
	}
}
