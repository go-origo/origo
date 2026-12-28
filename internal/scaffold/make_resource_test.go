package scaffold

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-origo/origo/internal/check"
)

var resourceNow = time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)

// dbProject writes a project that origo new --with=db would, without
// building it.
func dbProject(t *testing.T, with ...string) (string, Module) {
	t.Helper()
	plan, err := NewProject(Project{Name: "demo", Module: "example.com/demo", Replace: repoRoot(t), With: append(with, "db")})
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(t.TempDir(), "demo")
	if err := plan.Write(dir); err != nil {
		t.Fatal(err)
	}
	m, err := FindModule(dir)
	if err != nil {
		t.Fatal(err)
	}
	return dir, m
}

func TestNewResourceRejects(t *testing.T) {
	dir, m := dbProject(t, "http")
	for name, mr := range map[string]MakeResource{
		"lower":         {Name: "post"},
		"unknown part":  {Name: "Post", With: []string{"seeder"}},
		"unknown chan":  {Name: "Post", Channels: []string{"grpc"}},
		"no model":      {Name: "Post", With: []string{}},
		"factory alone": {Name: "Hello", With: []string{"factory"}},
	} {
		if _, err := NewResource(m, mr); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
	if _, err := NewResource(Module{Root: t.TempDir(), Path: "example.com/x"}, MakeResource{Name: "Post"}); err == nil || !strings.Contains(err.Error(), "origo new --with=db") {
		t.Errorf("outside a db app: %v", err)
	}

	p, err := NewResource(m, MakeResource{Name: "BlogPost", Now: resourceNow})
	if err != nil {
		t.Fatal(err)
	}
	var paths []string
	for _, f := range p.Files {
		paths = append(paths, f.Path)
	}
	if got := strings.Join(paths, " "); got != "models/blog_post.go database/migrations/2026_12_15_100000_create_blog_posts_table.go database/factories/blog_post.go blogposts/blogposts.go blogposts/blogposts_test.go" {
		t.Errorf("files: %s", got)
	}
	if !strings.Contains(p.Next, "Command(blogposts.Create)") || strings.Contains(p.Next, `.HTTP(`) || !strings.Contains(p.Next, "--channels=") {
		t.Errorf("Call-only registration:\n%s", p.Next)
	}
	if err := p.Write(dir); err != nil {
		t.Fatal(err)
	}
	// The package exists now: a second run writes nothing.
	if _, err := NewResource(m, MakeResource{Name: "BlogPost", With: []string{}}); err == nil || !strings.Contains(err.Error(), "already holds") {
		t.Errorf("again: %v", err)
	}

	// An existing model: its writable fields become the inputs.
	model := "package models\n\nimport \"time\"\n\ntype Note struct {\n\tID int64\n\tBody string `db:\"text\"`\n\tPinned bool\n\tDue *time.Time\n\tMeta map[string]string `db:\",json\"`\n\tAuthor *Hello `model:\"belongs_to\"`\n\tsecret string\n\tCreatedAt time.Time\n}\n\ntype Hello struct{ ID int64 }\n"
	if err := os.WriteFile(filepath.Join(dir, "models", "note.go"), []byte(model), 0o600); err != nil {
		t.Fatal(err)
	}
	p, err = NewResource(m, MakeResource{Name: "Note", With: []string{}, Channels: []string{"http", "cli"}})
	if err != nil {
		t.Fatal(err)
	}
	src := string(p.Files[0].Body)
	for _, want := range []string{"Body   string     `json:\"text\" validate:\"required,max=255\"`", "Pinned bool", "Due    *time.Time", "core.Sometimes[*time.Time] `db:\"due\"`", "CreatedAt: m.CreatedAt,"} {
		if !strings.Contains(src, want) {
			t.Errorf("notes.go lacks %q:\n%s", want, src)
		}
	}
	if strings.Contains(src, "Meta") || strings.Contains(src, "Author") || strings.Contains(src, "UpdatedAt") {
		t.Errorf("notes.go has a field it cannot write:\n%s", src)
	}
	if !strings.Contains(p.Next, `	api.HTTP("PATCH /notes/{id}").CLI("notes update")`) {
		t.Errorf("registration:\n%s", p.Next)
	}
}

// TestNewResourceOwner gives the records of an app with auth to the user who creates them,
// unless Shared.
func TestNewResourceOwner(t *testing.T) {
	t.Parallel()
	plan, err := NewProject(Project{Name: "demo", Module: "example.com/demo", Replace: repoRoot(t), With: []string{"http", "sqlite", "auth"}})
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(t.TempDir(), "demo")
	if err := plan.Write(dir); err != nil {
		t.Fatal(err)
	}
	m := Module{Root: dir, Path: "example.com/demo"}
	source := func(mr MakeResource) (files, next string) {
		t.Helper()
		mr.Channels, mr.Now = []string{"http"}, resourceNow
		p, err := NewResource(m, mr)
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range p.Files {
			files += string(f.Body)
		}
		return files, p.Next
	}
	src, next := source(MakeResource{Name: "Order"})
	for _, want := range []string{"`ext:\"auth\"`", `db.Eq("user_id", user.ID)`, `t.ForeignID("user_id").Constrained().CascadeOnDelete()`, "UserID: in.User.ID"} {
		if !strings.Contains(src, want) {
			t.Errorf("no %q in:\n%s", want, src)
		}
	}
	if strings.Contains(src, `json:"user_id"`) || strings.Contains(next, "WithAuth()") || !strings.Contains(next, "--shared") {
		t.Errorf("the owner is an input, or the notes are wrong:\n%s\n%s", src, next)
	}
	if src, next = source(MakeResource{Name: "Order", Shared: true}); strings.Contains(src, "user_id") || !strings.Contains(next, "WithAuth()") {
		t.Errorf("shared:\n%s\n%s", src, next)
	}

	write := func(fields string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, "models", "note.go"), []byte("package models\n\ntype Note struct {\n\tID int64\n\tBody string\n"+fields+"}\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("")
	if _, err := NewResource(m, MakeResource{Name: "Note", With: []string{}}); err == nil || !strings.Contains(err.Error(), "--shared") {
		t.Errorf("a model without an owner: %v", err)
	}
	write("\tUserID int64 `db:\"author\"`\n")
	if src, _ = source(MakeResource{Name: "Note", With: []string{}}); !strings.Contains(src, `db.Eq("author", user.ID)`) || strings.Contains(src, `json:"author"`) {
		t.Errorf("an existing model:\n%s", src)
	}
}

// TestNewResourceArticle writes "an" before a name with a vowel, in the
// comments and the printed summaries.
func TestNewResourceArticle(t *testing.T) {
	t.Parallel()
	_, m := dbProject(t)
	for name, want := range map[string]string{"Article": "an article", "Item": "an item", "Post": "a post", "User": "a user"} {
		p, err := NewResource(m, MakeResource{Name: name, Channels: []string{"http"}, Now: resourceNow})
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(p.Next, `Summary: "Creates `+want+`"`) {
			t.Errorf("%s registration:\n%s", name, p.Next)
		}
		var src string
		for _, f := range p.Files {
			if f.Path == strings.ToLower(name)+"s/"+strings.ToLower(name)+"s.go" {
				src = string(f.Body)
			}
		}
		if !strings.Contains(src, "// Create creates "+want+".") {
			t.Errorf("%s commands lack %q:\n%s", name, "Create creates "+want, src)
		}
	}
}

// TestNewResourceBuilds generates a resource in a new db app, registers it
// as printed and runs its test: on SQLite, and on PostgreSQL against
// ORIGO_TEST_POSTGRES_DSN when set.
func TestNewResourceBuilds(t *testing.T) {
	if testing.Short() {
		t.Skip("builds a generated project")
	}
	needsDeps(t, []string{"db"})
	t.Run("db", func(t *testing.T) {
		testResourceBuilds(t, os.Getenv("ORIGO_TEST_POSTGRES_DSN"), "http", "cli")
	})
	t.Run("sqlite", func(t *testing.T) { testResourceBuilds(t, "sqlite://test.db", "http", "cli", "sqlite") })
	t.Run("sqlite in memory", func(t *testing.T) { testResourceBuilds(t, "", "http", "cli", "sqlite") })
}

func testResourceBuilds(t *testing.T, dsn string, with ...string) {
	t.Setenv("DATABASE_URL", dsn)
	dir, m := dbProject(t, with...)
	p, err := NewResource(m, MakeResource{Name: "Post", Channels: []string{"http", "cli"}, Now: resourceNow})
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Write(dir); err != nil {
		t.Fatal(err)
	}
	// Paste each printed snippet where it says.
	snippet := func(after string) string {
		_, rest, ok := strings.Cut(p.Next, after)
		if !ok {
			t.Fatalf("no %q in:\n%s", after, p.Next)
		}
		_, rest, _ = strings.Cut(rest, "\n\n\t")
		code, _, _ := strings.Cut(rest, "\n\n")
		return code
	}
	edit := func(file, old, add string) {
		t.Helper()
		path := filepath.Join(dir, filepath.FromSlash(file))
		src, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(src), old) {
			t.Fatalf("%s has no %q", file, old)
		}
		if err := os.WriteFile(path, []byte(strings.Replace(string(src), old, old+add, 1)), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	edit("bootstrap/bootstrap.go", "c.Models = []db.Model{", strings.TrimSuffix(snippet("Add it to db.Config.Models"), ","))
	edit("bootstrap/bootstrap.go", "import (", "\n\t\"example.com/demo/models\"\n\t\"github.com/go-origo/origo/database/model\"")
	edit("database/migrations/migrations.go", "var All = []migrate.Migration{", snippet("Add it to migrations.All"))
	edit("routes/routes.go", "Command(hello.Greet)", "\n\t"+snippet("Register the commands"))
	edit("routes/routes.go", "import (", "\n\t\"example.com/demo/posts\"")
	goCmd(t, dir, "mod", "tidy")
	goCmd(t, dir, "vet", "./...")
	out := goCmd(t, dir, "test", "-count=1", "-v", "-run", "TestPostCommands", "./posts")
	if (dsn != "" || slices.Contains(with, "sqlite")) && !strings.Contains(out, "--- PASS: TestPostCommands") {
		t.Fatalf("the generated test did not run:\n%s", out)
	}
	if slices.Contains(with, "sqlite") == strings.Contains(p.Next, "DATABASE_URL=postgres://") {
		t.Errorf("Next names the wrong database:\n%s", p.Next)
	}
	diags, err := check.Analyze(t.Context(), dir, "./...")
	if err != nil || len(diags) > 0 {
		t.Fatalf("origo check: %v %v", diags, err)
	}
}
