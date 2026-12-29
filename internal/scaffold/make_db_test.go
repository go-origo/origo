package scaffold

import (
	"errors"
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

// TestNewMigrationBuilds registers migrations in a new app and lists its commands.
func TestNewMigrationBuilds(t *testing.T) {
	if testing.Short() {
		t.Skip("builds a generated project")
	}
	needsDeps(t, []string{"db"})
	dir, m := dbProject(t, "cli")
	for _, name := range []string{"create_posts_table", "add_title_to_posts_table", "seed_admin"} {
		p, err := NewMigration(m, MakeMigration{Name: name, Now: now})
		if err != nil {
			t.Fatal(err)
		}
		if err := errors.Join(p.Register(dir), p.Write(dir)); err != nil {
			t.Fatal(err)
		}
	}
	goCmd(t, dir, "mod", "tidy")
	goCmd(t, dir, "vet", "./...")
	goCmd(t, dir, "test", "-count=1", "./...")
	if diags, err := check.Analyze(t.Context(), dir, "./..."); err != nil || len(diags) > 0 {
		t.Fatalf("origo check: %v %v", diags, err)
	}
	// The app starts without a database and lists its migrate commands.
	goCmd(t, dir, "run", ".", "route:list")
}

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
