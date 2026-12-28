package scaffold

import (
	"errors"
	"go/parser"
	"go/token"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/go-origo/origo/internal/check"
)

func readFile(t *testing.T, dir, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(name)))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func registeredResource(t *testing.T) (string, Module, *Plan) {
	t.Helper()
	dir, m := dbProject(t, "http", "cli")
	p, err := NewResource(m, MakeResource{Name: "Post", Channels: []string{"http", "cli"}, Now: resourceNow})
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Register(dir); err != nil {
		t.Fatal(err)
	}
	return dir, m, p
}

func TestRegisterResource(t *testing.T) {
	dir, _, p := registeredResource(t)
	if err := p.Write(dir); err != nil {
		t.Fatal(err)
	}
	routes := readFile(t, dir, "routes/routes.go")
	if n := strings.Count(routes, `"example.com/demo/posts"`); n != 1 {
		t.Fatalf("posts imported %d times:\n%s", n, routes)
	}
	for _, want := range []string{"Command(posts.Create)", "Command(posts.Delete)", "Command(hello.Greet)"} {
		if !strings.Contains(routes, want) {
			t.Fatalf("routes.go has no %s:\n%s", want, routes)
		}
	}
	boot := readFile(t, dir, "bootstrap/bootstrap.go")
	for _, want := range []string{"model.Of[models.Post](),", `"example.com/demo/models"`, `"github.com/go-origo/origo/database/model"`} {
		if !strings.Contains(boot, want) {
			t.Fatalf("bootstrap.go has no %s:\n%s", want, boot)
		}
	}
	if m := readFile(t, dir, "database/migrations/migrations.go"); !strings.Contains(m, "Run: createPostsTable},") {
		t.Fatalf("migrations.go:\n%s", m)
	}
	// Once written, the same registrations are already there: nothing to edit.
	again := &Plan{Registrations: p.Registrations}
	if err := again.Register(dir); err != nil || len(again.Edits) != 0 {
		t.Fatalf("second Register: %v, %d edits", err, len(again.Edits))
	}
}

func TestRegisterMissingAnchorPlansNothing(t *testing.T) {
	dir, m := dbProject(t, "http")
	path := filepath.Join(dir, "routes", "routes.go")
	src := strings.Replace(readFile(t, dir, "routes/routes.go"), "func Register(", "func register(", 1)
	if err := os.WriteFile(path, []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}
	p, err := NewCommand(m, MakeCommand{Ref: "todos.Archive"})
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Register(dir); err == nil || !strings.Contains(err.Error(), "routes declares no func Register") {
		t.Fatalf("Register = %v", err)
	}
	if len(p.Edits) != 0 {
		t.Fatalf("planned %d edits", len(p.Edits))
	}
}

func TestRegisterWriteRollsBack(t *testing.T) {
	dir, _, p := registeredResource(t)
	before := snapshot(t, dir)
	routes := readFile(t, dir, "routes/routes.go")
	// The creates succeed, then the last edit fails: everything goes back.
	calls, fail := 0, len(p.Files)+len(p.Edits)
	orig := writeFile
	t.Cleanup(func() { writeFile = orig })
	writeFile = func(f *os.File, body []byte) error {
		if calls++; calls == fail {
			return errors.New("disk full")
		}
		return orig(f, body)
	}
	if err := p.Write(dir); err == nil || !strings.Contains(err.Error(), "disk full") {
		t.Fatalf("Write = %v", err)
	}
	samePaths(t, before, snapshot(t, dir))
	if got := readFile(t, dir, "routes/routes.go"); got != routes {
		t.Fatalf("routes.go was not restored:\n%s", got)
	}
}

func TestRegisterRefusesChangedFile(t *testing.T) {
	dir, _, p := registeredResource(t)
	path := filepath.Join(dir, "routes", "routes.go")
	if err := os.WriteFile(path, []byte(readFile(t, dir, "routes/routes.go")+"\n// edited\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := p.Write(dir); err == nil || !strings.Contains(err.Error(), "changed since") {
		t.Fatalf("Write = %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "posts")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("posts/ was created: %v", err)
	}
}

func TestRegisterImportClash(t *testing.T) {
	dir, m := dbProject(t, "http")
	path := filepath.Join(dir, "routes", "routes.go")
	src := strings.Replace(readFile(t, dir, "routes/routes.go"), `"example.com/demo/hello"`, "todos \"example.com/demo/hello\"", 1)
	src = strings.Replace(src, "hello.Greet", "todos.Greet", 1)
	if err := os.WriteFile(path, []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}
	p, err := NewCommand(m, MakeCommand{Ref: "todos.Archive"})
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Register(dir); err == nil || !strings.Contains(err.Error(), "todos already names") {
		t.Fatalf("Register = %v", err)
	}
}

// The generated project builds once --register added the registrations, and
// origo check finds no command left unregistered.
func TestRegisterResourceBuilds(t *testing.T) {
	if testing.Short() {
		t.Skip("builds a generated project")
	}
	needsDeps(t, []string{"db"})
	dir, _, p := registeredResource(t)
	if err := p.Write(dir); err != nil {
		t.Fatal(err)
	}
	goCmd(t, dir, "mod", "tidy")
	goCmd(t, dir, "vet", "./...")
	diags, err := check.Analyze(t.Context(), dir, "./...")
	if err != nil || len(diags) > 0 {
		t.Fatalf("origo check: %v %v", diags, err)
	}
}

// FuzzRegister makes the edits of every recipe in any file: the result parses, and making
// them again changes nothing.
func FuzzRegister(f *testing.F) {
	a := &adder{data: appData{Module: "example.com/demo", Snake: "demo", HTTP: true}}
	render := func(s *string) {
		out, err := a.render(*s)
		if err != nil {
			f.Fatal(err)
		}
		*s = out
	}
	var edits []Registration
	for _, r := range Recipes {
		for _, e := range r.Edits {
			e.Imports = slices.Clone(e.Imports)
			render(&e.Entry)
			for i := range e.Imports {
				render(&e.Imports[i].Path)
			}
			edits = append(edits, e)
		}
	}
	plan, err := NewProject(Project{Name: "demo", Module: "example.com/demo", Version: "v0.5.0", With: []string{"http", "db"}})
	if err != nil {
		f.Fatal(err)
	}
	for _, file := range plan.Files {
		if path.Ext(file.Path) == ".go" {
			f.Add(string(file.Body))
		}
	}
	f.Fuzz(func(t *testing.T, src string) {
		for _, r := range edits {
			out, _, err := insert("x.go", []byte(src), r)
			if err != nil {
				continue
			}
			if _, err := parser.ParseFile(token.NewFileSet(), "x.go", out, 0); err != nil {
				t.Fatalf("%v %s: %v\n%s", r.Anchor, r.Entry, err, out)
			}
			again, _, err := insert("x.go", out, r)
			if err != nil || string(again) != string(out) {
				t.Fatalf("%v %s: again: %v\n%s\nafter\n%s", r.Anchor, r.Entry, err, again, out)
			}
		}
	})
}
