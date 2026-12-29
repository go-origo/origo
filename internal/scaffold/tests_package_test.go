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
		"package e2e\n":                      "holds package e2e",
		"package tests\n\ntype App struct{}": "declares App or Options",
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
