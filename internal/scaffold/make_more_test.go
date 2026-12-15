package scaffold

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-origo/origo/internal/check"
)

func TestMakeMoreRejects(t *testing.T) {
	root := t.TempDir()
	m := Module{Root: root, Path: "example.com/demo"}
	if err := os.MkdirAll(filepath.Join(root, "todos"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "todos", "todos.go"), []byte("package todos\n\nvar Completed int\n\ntype PurgeOutput struct{}\n\nfunc Audit() {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, f := range map[string]func() error{
		"event clash":      func() error { _, err := NewEvent(m, MakeEvent{Ref: "todos.Completed"}); return err },
		"event lower":      func() error { _, err := NewEvent(m, MakeEvent{Ref: "todos.completed"}); return err },
		"event no package": func() error { _, err := NewEvent(m, MakeEvent{Ref: "Completed"}); return err },
		"middleware clash": func() error { _, err := NewMiddleware(m, MakeMiddleware{Ref: "todos.Audit"}); return err },
		"job output clash": func() error { _, err := NewJob(m, MakeJob{Ref: "todos.Purge"}); return err },
		"job schedule":     func() error { _, err := NewJob(m, MakeJob{Ref: "todos.Sweep", Schedule: "@every 1h\")"}); return err },
		"module exists":    func() error { _, err := NewModule(m, MakeModule{Dir: "todos"}); return err },
		"module name":      func() error { _, err := NewModule(m, MakeModule{Dir: "my-payments"}); return err },
		"module outside":   func() error { _, err := NewModule(m, MakeModule{Dir: "../payments"}); return err },
		"module empty":     func() error { _, err := NewModule(m, MakeModule{}); return err },
	} {
		if err := f(); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
	p, err := NewEvent(m, MakeEvent{Ref: "todos.Archived", Keyed: true})
	if err != nil {
		t.Fatal(err)
	}
	if p.Files[0].Path != "todos/archived.go" || !strings.Contains(string(p.Files[0].Body), `core.KeyedEvent[ArchivedPayload]("todos.archived")`) ||
		!strings.Contains(p.Next, `"todos.archived/<key>"`) {
		t.Errorf("keyed event: %s\n%s", p.Files[0].Body, p.Next)
	}
}

// TestMakeMoreBuilds generates each kind in a new project and runs their
// tests, then checks that the printed job registration and module import
// compile.
func TestMakeMoreBuilds(t *testing.T) {
	if testing.Short() {
		t.Skip("builds a generated project")
	}
	plan, err := NewProject(Project{Name: "demo", Module: "example.com/demo", Replace: repoRoot(t), With: []string{"http", "cron"}})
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
	var nexts []string
	for _, f := range []func() (*Plan, error){
		func() (*Plan, error) {
			return NewEvent(m, MakeEvent{Ref: "todos.Completed", Summary: "a todo is completed"})
		},
		func() (*Plan, error) { return NewEvent(m, MakeEvent{Ref: "todos.Archived", Keyed: true}) },
		func() (*Plan, error) { return NewMiddleware(m, MakeMiddleware{Ref: "auth.RequireAdmin"}) },
		func() (*Plan, error) { return NewJob(m, MakeJob{Ref: "todos.PurgeExpired", Schedule: "0 3 * * *"}) },
		func() (*Plan, error) { return NewModule(m, MakeModule{Dir: "internal/payments"}) },
	} {
		p, err := f()
		if err != nil {
			t.Fatal(err)
		}
		if err := p.Write(dir); err != nil {
			t.Fatal(err)
		}
		nexts = append(nexts, p.Next)
	}
	// The job and the middleware are not registered yet: check says so.
	goCmd(t, dir, "mod", "tidy")
	goCmd(t, dir, "vet", "./...")
	goCmd(t, dir, "test", "-count=1", "./...")
	diags, err := check.Analyze(t.Context(), dir, "./...")
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range diags {
		if d.Code != check.CodeUnregistered || !strings.Contains(d.Message, "PurgeExpired") {
			t.Errorf("%v", d)
		}
	}

	// Paste the job's registration and the module's import as printed.
	_, cronLine, _ := strings.Cut(nexts[3], "\n\n\t")
	cronLine, _, _ = strings.Cut(cronLine, "\n")
	_, imp, _ := strings.Cut(nexts[4], "\n\n\t")
	imp, _, _ = strings.Cut(imp, "\n")
	routes := filepath.Join(dir, "routes", "routes.go")
	src, err := os.ReadFile(routes)
	if err != nil {
		t.Fatal(err)
	}
	out := strings.Replace(string(src), "import (", "import (\n\t\"example.com/demo/todos\"\n\t"+imp, 1)
	out = strings.Replace(out, "Command(hello.Greet)", "Command(hello.Greet)\n\t"+cronLine, 1)
	if err := os.WriteFile(routes, []byte(out), 0o600); err != nil {
		t.Fatal(err)
	}
	goCmd(t, dir, "vet", "./...")
	if diags, err := check.Analyze(t.Context(), dir, "./..."); err != nil || len(diags) > 0 {
		t.Fatalf("after registering: %v %v", diags, err)
	}
}
