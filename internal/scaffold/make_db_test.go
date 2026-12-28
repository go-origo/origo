package scaffold

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-origo/origo/internal/check"
)

var now = time.Date(2026, 12, 14, 10, 15, 0, 0, time.FixedZone("CET", 3600))

func TestNewMigration(t *testing.T) {
	m := Module{Root: t.TempDir(), Path: "example.com/x"}
	for _, c := range []struct {
		mm         MakeMigration
		file, want string
	}{
		{MakeMigration{Name: "create_posts_table"}, "database/migrations/2026_12_14_091500_create_posts_table.go", `schema.Create(ctx, "posts"`},
		{MakeMigration{Name: "add_title_to_posts_table"}, "database/migrations/2026_12_14_091500_add_title_to_posts_table.go", `schema.Table(ctx, "posts"`},
		{MakeMigration{Name: "backfill", Table: "users"}, "database/migrations/2026_12_14_091500_backfill.go", `schema.Table(ctx, "users"`},
		{MakeMigration{Name: "make_tags", Create: "tags", Dir: "db/m"}, "db/m/2026_12_14_091500_make_tags.go", `schema.Create(ctx, "tags"`},
		{MakeMigration{Name: "seed_admin"}, "database/migrations/2026_12_14_091500_seed_admin.go", "return nil"},
	} {
		c.mm.Now = now
		p, err := NewMigration(m, c.mm)
		if err != nil {
			t.Fatalf("%s: %v", c.mm.Name, err)
		}
		if p.Files[0].Path != c.file || !strings.Contains(string(p.Files[0].Body), c.want) {
			t.Errorf("%s: %s\n%s", c.mm.Name, p.Files[0].Path, p.Files[0].Body)
		}
		if !strings.Contains(p.Next, `{Name: "`+strings.TrimSuffix(filepath.Base(c.file), ".go")+`", Run: `+Camel(c.mm.Name)+`},`) {
			t.Errorf("%s: Next = %s", c.mm.Name, p.Next)
		}
	}
	for _, c := range []struct {
		mm   MakeMigration
		want string
	}{
		{MakeMigration{Name: "CreatePosts"}, "lower snake case"},
		{MakeMigration{Name: "1st"}, "lower snake case"},
		{MakeMigration{Name: "x", Create: "a", Table: "b"}, "give one"},
		{MakeMigration{Name: "x", Dir: "../up"}, "inside the module"},
	} {
		if _, err := NewMigration(m, c.mm); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%+v: %v, want %q", c.mm, err, c.want)
		}
	}
}

// A migration is empty as make:migration writes it, until it does something.
func TestMigrationFiles(t *testing.T) {
	m := Module{Root: t.TempDir(), Path: "example.com/x"}
	for _, name := range []string{"create_posts_table", "add_title_to_posts_table", "seed_admin"} {
		p, err := NewMigration(m, MakeMigration{Name: name, Now: now})
		if err != nil {
			t.Fatal(err)
		}
		if err := p.Write(m.Root); err != nil {
			t.Fatal(err)
		}
	}
	const title, admin = "2026_12_14_091501_add_title_to_posts_table", "2026_12_14_091502_seed_admin"
	files := MigrationFiles(m.Root)
	if len(files) != 3 || files[0].Empty || files[1].Name != title || !files[1].Empty || files[2].Name != admin || !files[2].Empty {
		t.Fatalf("%+v", files)
	}
	// The comments of the template may stay.
	rewrite(t, m.Root, "database/migrations/"+title+".go", "Nullable().\n", "Nullable().\n\t\tt.String(\"title\")\n")
	rewrite(t, m.Root, "database/migrations/"+admin+".go", "\treturn nil", "\tprintln()\n\treturn nil")
	after := MigrationFiles(m.Root)
	if after[1].Empty || after[2].Empty || after[0] != files[0] || after[1].Sum == files[1].Sum {
		t.Errorf("filled in: %+v", after)
	}
	if got := MigrationFiles(t.TempDir()); len(got) != 0 {
		t.Errorf("no migrations: %+v", got)
	}
}

func TestNewModelRejects(t *testing.T) {
	root := t.TempDir()
	m := Module{Root: root, Path: "example.com/x"}
	if err := os.MkdirAll(filepath.Join(root, "database", "factories"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "database", "factories", "f.go"), []byte("package factories\n\nvar Post = 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		mm   MakeModel
		want string
	}{
		{MakeModel{Name: "post"}, "exported Go type"},
		{MakeModel{Name: "Post", Factory: true}, "database/factories already declares Post"},
		{MakeModel{Name: "Tag", Factory: true, FactoryDir: "models"}, "other than the model's"},
	} {
		if _, err := NewModel(m, c.mm); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%+v: %v, want %q", c.mm, err, c.want)
		}
	}
	p, err := NewModel(m, MakeModel{Name: "Category", Migration: true, Now: now})
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Files) != 2 || p.Files[1].Path != "database/migrations/2026_12_14_091500_create_categories_table.go" {
		t.Fatalf("files: %+v", p.Files)
	}
}

func TestNewModelBuilds(t *testing.T) {
	if testing.Short() {
		t.Skip("builds a generated project")
	}
	needsDeps(t, []string{"db"})
	plan, err := NewProject(Project{Name: "demo", Module: "example.com/demo", Replace: repoRoot(t), With: []string{"cli", "db"}})
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(t.TempDir(), "demo")
	if err := plan.Write(dir); err != nil {
		t.Fatal(err)
	}
	m := Module{Root: dir, Path: "example.com/demo"}
	var nexts []string
	add := func(p *Plan, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		if err := p.Write(dir); err != nil {
			t.Fatal(err)
		}
		nexts = append(nexts, p.Next)
	}
	add(NewModel(m, MakeModel{Name: "Post", Migration: true, Factory: true, Now: now}))
	add(NewMigration(m, MakeMigration{Name: "add_title_to_posts_table", Now: now.Add(time.Second)}))
	add(NewMigration(m, MakeMigration{Name: "seed_admin", Now: now.Add(2 * time.Second)}))
	// Made in a second other migrations use, its migration moves to the next
	// free one, since the time is the version Goose records.
	add(NewModel(m, MakeModel{Name: "Tag", Migration: true, Now: now}))
	if _, err := os.Stat(filepath.Join(dir, "database", "migrations", "2026_12_14_091503_create_tags_table.go")); err != nil {
		t.Fatal(err)
	}

	// Paste what was printed: the models in bootstrap, the migrations in All.
	var models, migrations []string
	for _, next := range nexts {
		for line := range strings.Lines(next) {
			switch line = strings.TrimSpace(line); {
			case strings.HasPrefix(line, "model.Of["):
				models = append(models, line)
			case strings.HasPrefix(line, "{Name:"):
				migrations = append(migrations, line)
			}
		}
	}
	if len(models) != 2 || len(migrations) != 4 {
		t.Fatalf("models %v, migrations %v", models, migrations)
	}
	edit(t, filepath.Join(dir, "bootstrap", "bootstrap.go"), map[string]string{
		"c.Models = []db.Model{}": "c.Models = []db.Model{" + strings.Join(models, " ") + "}",
		"import (":                "import (\n\t\"github.com/go-origo/origo/database/model\"\n\t\"example.com/demo/models\"",
	})
	edit(t, filepath.Join(dir, "database", "migrations", "migrations.go"), map[string]string{
		"var All = []migrate.Migration{}": "var All = []migrate.Migration{\n" + strings.Join(migrations, "\n") + "\n}",
	})
	// The factory is used, as a seeder or a test would.
	if err := os.WriteFile(filepath.Join(dir, "database", "factories", "use_test.go"),
		[]byte("package factories\n\nimport \"testing\"\n\nfunc TestPost(t *testing.T) {\n\tif p, err := Post.Make(t.Context()); err != nil || p.ID != 0 {\n\t\tt.Fatal(p, err)\n\t}\n}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	goCmd(t, dir, "mod", "tidy")
	goCmd(t, dir, "vet", "./...")
	goCmd(t, dir, "test", "-count=1", "./...")
	if diags, err := check.Analyze(t.Context(), dir, "./..."); err != nil || len(diags) > 0 {
		t.Fatalf("origo check: %v %v", diags, err)
	}
	// The app starts without a database, models listed, and lists its migrations commands.
	goCmd(t, dir, "run", ".", "route:list")
}

func edit(t *testing.T, name string, replace map[string]string) {
	t.Helper()
	b, err := os.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	s := string(b)
	for old, repl := range replace {
		if !strings.Contains(s, old) {
			t.Fatalf("%s lacks %q:\n%s", name, old, s)
		}
		s = strings.Replace(s, old, repl, 1)
	}
	if err := os.WriteFile(name, []byte(s), 0o600); err != nil {
		t.Fatal(err)
	}
}
