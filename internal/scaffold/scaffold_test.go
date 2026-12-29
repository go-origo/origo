package scaffold

import (
	"errors"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// snapshot lists every path under dir with its contents, to show a call left
// the tree as it was.
func snapshot(t *testing.T, dir string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		body := ""
		if d.Type().IsRegular() {
			b, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			body = string(b)
		}
		out[p] = d.Type().String() + body
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func samePaths(t *testing.T, before, after map[string]string) {
	t.Helper()
	if len(before) != len(after) {
		t.Fatalf("tree changed:\nbefore %v\nafter  %v", before, after)
	}
	for k, v := range before {
		if after[k] != v {
			t.Fatalf("%s changed", k)
		}
	}
}

func TestPlanWrite(t *testing.T) {
	root := t.TempDir()
	p := &Plan{}
	if err := p.Add("a/b/c.go", []byte("package   c")); err != nil {
		t.Fatal(err)
	}
	if err := p.Add("README.md", []byte("hi")); err != nil {
		t.Fatal(err)
	}
	if err := p.Write(root); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(root, "a/b/c.go")); string(b) != "package c\n" {
		t.Fatalf("c.go = %q, want gofmt'd", b)
	}
	before := snapshot(t, root)
	err := p.Write(root)
	if err == nil || !strings.Contains(err.Error(), "a/b/c.go: already exists") || !strings.Contains(err.Error(), "README.md: already exists") {
		t.Fatalf("second Write = %v, want both collisions", err)
	}
	samePaths(t, before, snapshot(t, root))
}

func TestPlanAddInvalidGo(t *testing.T) {
	if err := (&Plan{}).Add("x.go", []byte("package {")); err == nil {
		t.Fatal("invalid Go accepted")
	}
}

func TestPlanCheckRejects(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "file"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(root, "link")); err != nil {
		t.Skip(err)
	}
	for _, name := range []string{"/abs", "../up", "a/../../up", "a//b", "./a", `a\b`, "", "file/x", "link/x", "link"} {
		p := &Plan{Files: []File{{Path: name}}}
		before := snapshot(t, root)
		if err := p.Write(root); err == nil {
			t.Errorf("%q accepted", name)
		}
		samePaths(t, before, snapshot(t, root))
	}
	if entries, _ := os.ReadDir(outside); len(entries) > 0 {
		t.Fatal("wrote through the link")
	}
	dup := &Plan{Files: []File{{Path: "x"}, {Path: "x"}}}
	if err := dup.Check(root); err == nil || !strings.Contains(err.Error(), "generated twice") {
		t.Fatalf("duplicate: %v", err)
	}
}

func TestPlanWriteRollsBack(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "kept"), 0o750); err != nil {
		t.Fatal(err)
	}
	before := snapshot(t, root)
	calls := 0
	orig := writeFile
	t.Cleanup(func() { writeFile = orig })
	writeFile = func(f *os.File, body []byte) error {
		if calls++; calls == 3 {
			return errors.New("disk full")
		}
		return orig(f, body)
	}
	p := &Plan{Files: []File{{Path: "a/one"}, {Path: "kept/two"}, {Path: "new/deep/three"}}}
	if err := p.Write(root); err == nil || !strings.Contains(err.Error(), "disk full") {
		t.Fatalf("Write = %v", err)
	}
	samePaths(t, before, snapshot(t, root))
}

func TestPlanPrintWritesNothing(t *testing.T) {
	root := t.TempDir()
	p := &Plan{Files: []File{{Path: "b"}, {Path: "a/c"}}}
	var out strings.Builder
	p.Print(&out)
	if out.String() != "create a/c\ncreate b\n" {
		t.Fatalf("Print = %q", out.String())
	}
	if entries, _ := os.ReadDir(root); len(entries) > 0 {
		t.Fatal("Print wrote")
	}
}

func TestNames(t *testing.T) {
	for _, c := range []struct{ in, pascal, camel, snake, kebab string }{
		{"CreatePost", "CreatePost", "createPost", "create_post", "create-post"},
		{"create_post", "CreatePost", "createPost", "create_post", "create-post"},
		{"HTTPServer", "HttpServer", "httpServer", "http_server", "http-server"},
		{"userID2", "UserId2", "userId2", "user_id2", "user-id2"},
	} {
		if got := []string{Pascal(c.in), Camel(c.in), Snake(c.in), Kebab(c.in)}; !slices.Equal(got, []string{c.pascal, c.camel, c.snake, c.kebab}) {
			t.Errorf("%s: got %v", c.in, got)
		}
	}
	if Table("Post") != "posts" || Table("Category") != "categories" {
		t.Errorf("Table: %s %s", Table("Post"), Table("Category"))
	}
}

func TestNewProjectRejects(t *testing.T) {
	for _, c := range []struct {
		p    Project
		want string
	}{
		{Project{Name: "1app", Version: "v1.0.0"}, "app name"},
		{Project{Name: "my app", Version: "v1.0.0"}, "app name"},
		{Project{Name: "app", Module: "a//b", Version: "v1.0.0"}, "module path"},
		{Project{Name: "app", Version: "(devel)"}, "--origo-version"},
		{Project{Name: "app", Version: "v1.0.0", With: []string{"smtp"}}, `unknown "smtp"`},
		{Project{Name: "app", Version: "v1.0.0", With: []string{"cron"}}, "at least one channel"},
		{Project{Name: "app", Version: "v1.0.0", With: []string{"mail"}}, "at least one channel"},
		{Project{Name: "app", Version: "v1.0.0", With: []string{"cli"}, Minimal: true}, "give one"},
		{Project{Name: "app", Version: "v1.0.0", With: []string{"sqlite", "queue"}}, "queue needs PostgreSQL"},
		{Project{Name: "app", Version: "v0.3.1-0.20261214152838-3487b4775621+dirty"}, "development build"},
		{Project{Name: "app", Version: "0.3.0"}, "want a module version"},
		{Project{Name: "app", Version: "v0.3"}, "want a module version"},
		{Project{Name: "app", Version: "v01.0.0"}, "want a module version"},
		{Project{Name: "tool", Version: "v1.0.0"}, "a word of the go command"},
		{Project{Name: "time", Version: "v1.0.0"}, "standard library"},
		{Project{Name: "net", Version: "v1.0.0"}, "standard library"},
	} {
		if _, err := NewProject(c.p); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%+v: %v, want %q", c.p, err, c.want)
		}
	}
}

func TestNewProjectAccepts(t *testing.T) {
	for _, p := range []Project{
		{Name: "time", Module: "example.com/time", Version: "v1.0.0"},  // a std name with --module
		{Name: "app", Version: "v0.3.1-0.20261214152838-3487b4775621"}, // a pseudo-version
		{Name: "app", Version: "v1.0.0-rc.1"},
	} {
		if _, err := NewProject(p); err != nil {
			t.Errorf("%+v: %v", p, err)
		}
	}
	// WebSocket needs the web server, so ws alone brings http.
	p, err := NewProject(Project{Name: "app", Version: "v1.0.0", With: []string{"ws"}})
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range p.Files {
		if f.Path == "bootstrap/bootstrap.go" && !strings.Contains(string(f.Body), "web.New(web.Config{") {
			t.Fatalf("ws without HTTP:\n%s", f.Body)
		}
	}
}

func TestNewProjectGoMod(t *testing.T) {
	p, err := NewProject(Project{Name: "app", Version: "v0.3.0", With: []string{"cli", "grpc"}})
	if err != nil {
		t.Fatal(err)
	}
	mod := string(p.Files[slices.IndexFunc(p.Files, func(f File) bool { return f.Path == "go.mod" })].Body)
	if !strings.Contains(mod, "github.com/go-origo/origo v0.3.0") || !strings.Contains(mod, "github.com/go-origo/origo/grpc v0.3.0") ||
		strings.Contains(mod, "replace") || strings.Contains(mod, "database") {
		t.Fatalf("go.mod:\n%s", mod)
	}
	p, err = NewProject(Project{Name: "app", Replace: "/my checkout", With: []string{"cli", "db"}})
	if err != nil {
		t.Fatal(err)
	}
	mod = string(p.Files[slices.IndexFunc(p.Files, func(f File) bool { return f.Path == "go.mod" })].Body)
	if !strings.Contains(mod, `github.com/go-origo/origo => "/my checkout"`) || !strings.Contains(mod, `=> "/my checkout/database/postgres"`) {
		t.Fatalf("go.mod:\n%s", mod)
	}

	// sqlite is db with another driver, and an app with both lists the two.
	for _, c := range []struct {
		with     []string
		postgres bool
		want     map[string]string
	}{
		{[]string{"sqlite"}, false, map[string]string{"bootstrap/bootstrap.go": `_ "github.com/go-origo/origo/database/sqlite"`, "README.md": "on CLI and SQLite."}},
		{[]string{"db", "sqlite"}, true, map[string]string{"bootstrap/bootstrap.go": `_ "github.com/go-origo/origo/database/postgres"`, "README.md": "\nDATABASE_URL=postgres://"}},
	} {
		p, err = NewProject(Project{Name: "app", Version: "v0.4.0", With: c.with, Now: addNow})
		if err != nil {
			t.Fatal(err)
		}
		files := planned(p)
		maps.Copy(c.want, map[string]string{
			"go.mod": "database/sqlite v0.4.0", ".env.example": "\nDATABASE_URL=sqlite://storage/app.db\n", ".env": "\nDATABASE_URL=sqlite://storage/app.db\n",
			"storage/.gitignore": "*\n!.gitignore\n", "database/migrations/migrations.go": "var All",
		})
		for path, want := range c.want {
			if !strings.Contains(files[path], want) {
				t.Errorf("%v: %s lacks %q:\n%s", c.with, path, want, files[path])
			}
		}
		if want := "\n# APP_URL=http://localhost:8080\n# APP_FRONTEND_URL=http://localhost:5173\n"; !strings.Contains(files[".env.example"], want) {
			t.Errorf("%v: .env.example lacks %q:\n%s", c.with, want, files[".env.example"])
		}
		if strings.Contains(files["go.mod"], "database/postgres v0.4.0") != c.postgres {
			t.Errorf("%v: go.mod:\n%s", c.with, files["go.mod"])
		}
	}
}

// planned are the bodies of the files of p.
func planned(p *Plan) map[string]string {
	files := map[string]string{}
	for _, f := range p.Files {
		files[f.Path] = string(f.Body)
	}
	return files
}
