package scaffold

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-origo/origo/internal/check"
)

func TestNewCommandRejects(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "go.mod"), []byte("module example.com/x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "todos"), 0o750); err != nil {
		t.Fatal(err)
	}
	src := "package todos\n\ntype CompleteInput struct{}\n\nfunc (CompleteInput) Done() {}\n"
	if err := os.WriteFile(filepath.Join(root, "todos", "todos.go"), []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "cmd", "tool"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "cmd", "tool", "main.go"), []byte("package main\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	m, err := FindModule(filepath.Join(root, "todos"))
	if err != nil || m.Path != "example.com/x" || m.Root != root {
		t.Fatalf("FindModule = %+v %v", m, err)
	}
	for _, c := range []struct{ ref, want string }{
		{"Complete", "want <package>.<Name>"},
		{".Complete", "want <package>.<Name>"},
		{"todos.complete", "exported Go function"},
		{"todos.Com-plete", "exported Go function"},
		{"../up.Complete", "inside the module"},
		{"/abs.Complete", "inside the module"},
		{"todos.Complete", "already declares CompleteInput"},
		{"cmd/tool.Run", "package main"},
	} {
		if _, err := NewCommand(m, MakeCommand{Ref: c.ref}); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want %q", c.ref, err, c.want)
		}
	}
	if _, err := NewCommand(m, MakeCommand{Ref: "todos.Archive", With: []string{"smtp"}}); err == nil {
		t.Error("unknown channel accepted")
	}
	p, err := NewCommand(m, MakeCommand{Ref: "todos.ArchiveAll", With: CommandChannels})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`a.HTTP("POST /todos/archive-all").CLI("todos archive-all").MCP("todos_archive_all").WS("todos.archiveAll").GRPC("todos.v1.Todos/ArchiveAll")`, `"example.com/x/todos"`, "Command(todos.ArchiveAll)"} {
		if !strings.Contains(p.Next, want) {
			t.Errorf("Next lacks %s:\n%s", want, p.Next)
		}
	}
	if p.Files[0].Path != "todos/archive_all.go" || p.Files[1].Path != "todos/archive_all_test.go" {
		t.Errorf("files: %s, %s", p.Files[0].Path, p.Files[1].Path)
	}
}

func TestNewCommandDefaultChannels(t *testing.T) {
	for want, with := range map[string][]string{
		`api.HTTP("POST /todos/complete").CLI("todos complete").` + "\n":                       {"http", "cli", "ws"},
		`api.HTTP("POST /todos/complete").CLI("todos complete").MCP("todos_complete").` + "\n": nil,
	} {
		_, m := newApp(t, with...)
		p, err := NewCommand(m, MakeCommand{Ref: "todos.Complete"})
		if err != nil || !strings.Contains(p.Next, want) {
			t.Errorf("%v: %v\n%s", with, err, p.Next)
		}
	}
}

// The method GRPC comes from an extension, so without it the registration would not compile.
func TestNewCommandNeedsGRPC(t *testing.T) {
	_, m := newApp(t, "http", "cli")
	mc := MakeCommand{Ref: "todos.Complete", With: []string{"http", "grpc"}}
	if _, err := NewCommand(m, mc); err == nil || !strings.Contains(err.Error(), "run origo add grpc first") {
		t.Errorf("without grpc.Services: %v", err)
	}
	add(t, m, "grpc")
	if p, err := NewCommand(m, mc); err != nil || !strings.Contains(p.Next, `.GRPC("todos.v1.Todos/Complete")`) {
		t.Errorf("with grpc.Services: %v", err)
	}
}

// TestNewCommandBuilds leaves grpc out, so it builds offline: the gRPC binding
// is checked in TestNewCommandRejects.
func TestNewCommandBuilds(t *testing.T) {
	if testing.Short() {
		t.Skip("builds a generated project")
	}
	plan, err := NewProject(Project{Name: "demo", Module: "example.com/demo", Replace: repoRoot(t), With: []string{"http", "cli", "mcp", "ws"}})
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
	var imports, binds []string
	for _, mc := range []MakeCommand{
		{Ref: "todos.Complete", Summary: "marks a todo as done"},            // a new package
		{Ref: "hello.Farewell", With: []string{"http", "cli", "mcp", "ws"}}, // next to Greet
		{Ref: "internal/my-tools.Sweep", With: []string{"cli"}},             // a name that is not the directory's
	} {
		p, err := NewCommand(m, mc)
		if err != nil {
			t.Fatal(err)
		}
		if err := p.Write(dir); err != nil {
			t.Fatal(err)
		}
		head, bind, _ := strings.Cut(p.Next, "\n\n\t")
		if imp := head[strings.Index(head, `"`) : strings.LastIndex(head, `"`)+1]; imp != `"example.com/demo/hello"` {
			imports = append(imports, imp)
		}
		binds = append(binds, bind)
	}
	goCmd(t, dir, "mod", "tidy")
	goCmd(t, dir, "vet", "./...")
	goCmd(t, dir, "test", "-count=1", "./...")
	// The commands are not registered yet: origo check says so, and nothing else.
	diags, err := check.Analyze(t.Context(), dir, "./...")
	if err != nil {
		t.Fatal(err)
	}
	if len(diags) != 3 {
		t.Fatalf("diagnostics: %v", diags)
	}
	for _, d := range diags {
		if d.Code != check.CodeUnregistered {
			t.Errorf("%v", d)
		}
	}

	// The printed registration compiles as it is, and then check finds nothing.
	routes := filepath.Join(dir, "routes", "routes.go")
	src, err := os.ReadFile(routes)
	if err != nil {
		t.Fatal(err)
	}
	out := strings.Replace(string(src), "import (", "import (\n\t"+strings.Join(imports, "\n\t"), 1)
	out = strings.Replace(out, "Command(hello.Greet)", "Command(hello.Greet)\n\t"+strings.Join(binds, "\n\t"), 1)
	if err := os.WriteFile(routes, []byte(out), 0o600); err != nil {
		t.Fatal(err)
	}
	goCmd(t, dir, "vet", "./...")
	if diags, err := check.Analyze(t.Context(), dir, "./..."); err != nil || len(diags) > 0 {
		t.Fatalf("after registering: %v %v\n%s", diags, err, out)
	}
}
