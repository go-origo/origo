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

// registered plans a package with a command, and a migration, with their registrations in
// routes.Register and migrations.All.
func registered(t *testing.T) (string, *Plan) {
	t.Helper()
	dir, m := dbProject(t, "http", "cli")
	p, err := NewMigration(m, MakeMigration{Name: "create_posts_table", Now: now})
	if err != nil {
		t.Fatal(err)
	}
	c := Command{
		Package: "posts", Import: m.Path + "/posts", Func: "Create", Input: "CreateInput", Output: "CreateOutput",
		Summary: "creates a post", NewPackage: true, HTTP: "POST /posts", CLI: "posts create", Group: apiGroup,
	}
	if err := c.commandFiles(p, "posts"); err != nil {
		t.Fatal(err)
	}
	p.Registrations = append(p.Registrations, posts(c.Bind()))
	if err := p.Register(dir); err != nil {
		t.Fatal(err)
	}
	return dir, p
}

// posts registers entry in routes.Register, with the import of the package posts.
func posts(entry string) Registration {
	return Registration{Dir: "routes", Anchor: RoutesRegister, Entry: entry, Imports: []Import{
		{Path: origoPath + "/core"}, {Path: "example.com/demo/posts"},
	}}
}

func TestRegister(t *testing.T) {
	dir, p := registered(t)
	if err := p.Write(dir); err != nil {
		t.Fatal(err)
	}
	routes := readFile(t, dir, "routes/routes.go")
	if n := strings.Count(routes, `"example.com/demo/posts"`); n != 1 {
		t.Fatalf("posts imported %d times:\n%s", n, routes)
	}
	for _, want := range []string{"Command(posts.Create)", "Command(hello.Greet)"} {
		if !strings.Contains(routes, want) {
			t.Fatalf("routes.go has no %s:\n%s", want, routes)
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
	dir, _ := dbProject(t, "http")
	rewrite(t, dir, "routes/routes.go", "func Register(", "func register(")
	p := &Plan{Registrations: []Registration{posts(`a.HTTP("POST /posts").Command(posts.Create)`)}}
	if err := p.Register(dir); err == nil || !strings.Contains(err.Error(), "routes declares no func Register") {
		t.Fatalf("Register = %v", err)
	}
	if len(p.Edits) != 0 {
		t.Fatalf("planned %d edits", len(p.Edits))
	}
}

func TestRegisterWriteRollsBack(t *testing.T) {
	dir, p := registered(t)
	before := snapshot(t, dir)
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
}

func TestRegisterRefusesChangedFile(t *testing.T) {
	dir, p := registered(t)
	writeTestFile(t, dir, "routes/routes.go", readFile(t, dir, "routes/routes.go")+"\n// edited\n")
	if err := p.Write(dir); err == nil || !strings.Contains(err.Error(), "changed since") {
		t.Fatalf("Write = %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "posts")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("posts/ was created: %v", err)
	}
}

func TestRegisterImportClash(t *testing.T) {
	dir, _ := dbProject(t, "http")
	rewrite(t, dir, "routes/routes.go", `"example.com/demo/hello"`, `posts "example.com/demo/hello"`)
	rewrite(t, dir, "routes/routes.go", "hello.Greet", "posts.Greet")
	p := &Plan{Registrations: []Registration{posts(`a.HTTP("POST /posts").Command(posts.Create)`)}}
	if err := p.Register(dir); err == nil || !strings.Contains(err.Error(), "posts already names") {
		t.Fatalf("Register = %v", err)
	}
}

// The generated project builds once the registrations are added, and origo check finds no
// command left unregistered.
func TestRegisterBuilds(t *testing.T) {
	if testing.Short() {
		t.Skip("builds a generated project")
	}
	needsDeps(t, []string{"db"})
	dir, p := registered(t)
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
	a := &adder{data: projectData{Project: Project{Name: "demo", Module: "example.com/demo"}, HTTP: true}}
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
