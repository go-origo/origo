package scaffold

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// TestTestsPackage writes tests/tests.go to an app that gets a database, and to an older one
// when a generated test needs it.
func TestTestsPackage(t *testing.T) {
	t.Parallel()
	const file = "tests/tests.go"
	writes := func(p *Plan, err error) bool {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return slices.ContainsFunc(p.Files, func(f File) bool { return f.Path == file })
	}
	for _, c := range []struct {
		with []string
		want bool
		has  string
	}{
		{[]string{"cli"}, false, ""},
		{[]string{"db"}, true, "Without DATABASE_URL the test\n// is skipped."},
		{[]string{"sqlite"}, true, `cmp.Or(os.Getenv("DATABASE_URL"), "sqlite://:memory:")`},
	} {
		p, err := NewProject(Project{Name: "demo", Replace: repoRoot(t), With: c.with, Now: addNow})
		if got := writes(p, err); got != c.want {
			t.Errorf("origo new --with=%s writes %s: %v", c.with, file, got)
		} else if got && !strings.Contains(planned(p)[file], c.has) {
			t.Errorf("--with=%s: no %q in:\n%s", c.with, c.has, planned(p)[file])
		}
	}

	dir, m := newApp(t, "cli")
	if p, err := NewAdd(m, []string{"cache"}, addNow); writes(p, err) {
		t.Error("origo add cache writes it to an app without a database")
	}
	add(t, m, "sqlite")
	readFile(t, dir, file)

	// An app from before it, or whose developer deleted it.
	if err := os.RemoveAll(filepath.Join(dir, "tests")); err != nil {
		t.Fatal(err)
	}
	if p, err := NewAdd(m, []string{"cache/database"}, addNow); writes(p, err) {
		t.Error("origo add cache/database writes it again")
	}
	for _, f := range []string{"sqlite", "auth"} {
		if p, err := NewAdd(m, []string{f}, addNow); !writes(p, err) {
			t.Errorf("origo add %s does not write it", f)
		}
	}
	post := MakeResource{Name: "Post", Now: resourceNow}
	if p, err := NewResource(m, post); !writes(p, err) {
		t.Error("make:resource does not write it")
	}

	// A package of the app in its place.
	for src, want := range map[string]string{
		"package e2e\n":                       "holds package e2e",
		"package tests\n\ntype App struct{}":  "declares App or Options",
		"package tests\n\nfunc Helper() {}\n": "exists without New",
	} {
		writeTestFile(t, dir, file, src)
		if _, err := NewResource(m, post); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("make:resource over %q: %v", src, err)
		}
		if _, err := NewAdd(m, []string{"auth"}, addNow); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("auth over %q: %v", src, err)
		}
		if p, err := NewAdd(m, []string{"sqlite"}, addNow); writes(p, err) {
			t.Errorf("sqlite over %q", src)
		}
	}
	writeTestFile(t, dir, file, "package tests\n\nfunc New() {}\n")
	if p, err := NewResource(m, post); writes(p, err) {
		t.Error("make:resource replaces the New of the app")
	}
}

// testsNew overrides what tests.New sets.
const testsNew = `package tests_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	db "github.com/go-origo/origo/database"

	"example.com/demo/tests"
)

func TestNew(t *testing.T) {
	t.Setenv("DATABASE_URL", "postgres://unreachable.invalid/demo") // the machine's, which the test replaces
	dir := t.TempDir()
	url := "sqlite://" + filepath.ToSlash(filepath.Join(dir, "app.db"))
	a := tests.New(t, nil, func(o *tests.Options) {
		o.Env = o.Env.With(map[string]string{"DATABASE_URL": url})
	})
	a.HTTP("GET /up").OK()
	if err := a.DB.Run(func(ctx context.Context) error { return db.Ping(ctx) }); err != nil {
		t.Fatal(err)
	}
	if files, err := os.ReadDir(dir); err != nil || len(files) > 0 {
		t.Fatalf("the test used the file of DATABASE_URL: %v, %v", files, err)
	}
}
`

func TestTestsNewBuilds(t *testing.T) {
	if testing.Short() {
		t.Skip("builds a generated project")
	}
	needsDeps(t, []string{"sqlite"})
	t.Parallel()
	dir := installed(t, Project{With: []string{"http", "sqlite"}})
	writeTestFile(t, dir, "tests/new_test.go", testsNew)
	if out := builds(t, dir); !strings.Contains(out, "--- PASS: TestNew") {
		t.Errorf("the test did not run:\n%s", out)
	}
}
