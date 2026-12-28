package scaffold

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func newApp(t *testing.T, with ...string) (string, Module) {
	t.Helper()
	plan, err := NewProject(Project{Name: "demo", Module: "example.com/demo", Replace: repoRoot(t), With: with})
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(t.TempDir(), "demo")
	if err := plan.Write(dir); err != nil {
		t.Fatal(err)
	}
	return dir, Module{Root: dir, Path: "example.com/demo"}
}

func TestNewAdd(t *testing.T) {
	dir, m := newApp(t, "cli")
	for _, c := range []struct {
		features []string
		want     string
	}{
		{nil, "want a feature"},
		{[]string{"smtp"}, `unknown feature "smtp"`},
	} {
		if _, err := NewAdd(m, c.features); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%v: %v, want %q", c.features, err, c.want)
		}
	}
	if _, err := NewAdd(Module{Root: t.TempDir()}, []string{"http"}); err == nil || !strings.Contains(err.Error(), "laid out by origo new") {
		t.Errorf("outside an app: %v", err)
	}

	p, err := NewAdd(m, []string{"ws", "mcp", "cli", "grpc", "db", "hash", "auth"})
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Register(dir); err != nil {
		t.Fatal(err)
	}
	if len(p.Edits) != 1 || p.Edits[0].Path != "config/origo.go" {
		t.Fatalf("edits: %+v", p.Edits)
	}
	cfg := string(p.Edits[0].After)
	for _, want := range []string{
		`HTTP: &web.Config{Addr: "127.0.0.1:8080"`, `WS: &ws.Config{}`, `MCP: &mcp.Config{Path: "/mcp"}`,
		`grpc.New(grpc.Config{`, `"github.com/go-origo/origo/web"`, `"github.com/go-origo/origo/grpc"`,
	} {
		if !strings.Contains(cfg, want) {
			t.Errorf("config lacks %s:\n%s", want, cfg)
		}
	}
	if strings.Count(cfg, "CLI:") != 1 {
		t.Errorf("cli added twice:\n%s", cfg)
	}
	if len(p.Files) != 1 || p.Files[0].Path != "database/migrations/migrations.go" {
		t.Errorf("files: %+v", p.Files)
	}
	for _, want := range []string{"cli: already in config/origo.go.", "migrate.Commands[App]", `api := a.HTTP("/api").Branch()`, "go.mod replaces github.com/go-origo/origo: require and replace github.com/go-origo/origo/hash", "hash.Make(ctx", "auth.Auth[App, models.User]"} {
		if !strings.Contains(p.Next, want) {
			t.Errorf("Next lacks %q:\n%s", want, p.Next)
		}
	}
	if err := p.Write(dir); err != nil {
		t.Fatal(err)
	}

	// Again: everything is there, so nothing is planned.
	p, err = NewAdd(m, []string{"ws", "grpc", "db"})
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Register(dir); err != nil || len(p.Edits) != 0 || len(p.Files) != 0 {
		t.Fatalf("again: %v %+v %+v", err, p.Edits, p.Files)
	}
	for _, f := range []string{"http", "ws", "grpc", "db"} {
		if !strings.Contains(p.Next, f+": already in") {
			t.Errorf("again: no %s in\n%s", f, p.Next)
		}
	}

	// SQLite over an app that already has PostgreSQL changes nothing either.
	if p, err = NewAdd(m, []string{"sqlite"}); err != nil || len(p.Files) != 0 || !strings.Contains(p.Next, "already has a database") {
		t.Errorf("sqlite over db: %v\n%s", err, p.Next)
	}

	// Channels the user set without gRPC: add refuses to rewrite them.
	cfgPath := filepath.Join(dir, "config", "origo.go")
	b, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	b = []byte(strings.Replace(string(b), "grpc.New(", "grpcNew(", 1))
	if err := os.WriteFile(cfgPath, b, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := NewAdd(m, []string{"grpc"}); err == nil || !strings.Contains(err.Error(), "already sets Channels") {
		t.Errorf("grpc over Channels: %v", err)
	}
}

func TestNewAddSQLite(t *testing.T) {
	plan, err := NewProject(Project{Name: "demo", Module: "example.com/demo", Version: "v0.4.0", With: []string{"http"}})
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := plan.Write(dir); err != nil {
		t.Fatal(err)
	}
	p, err := NewAdd(Module{Root: dir, Path: "example.com/demo"}, []string{"db", "sqlite"})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"go get github.com/go-origo/origo/database/sqlite@v0.4.0", "{sqlite.Driver}", `FreshSchema: "main"`, "DATABASE_URL=sqlite://<app>.db"} {
		if !strings.Contains(p.Next, want) {
			t.Errorf("Next lacks %q:\n%s", want, p.Next)
		}
	}
	if strings.Contains(p.Next, "postgres") || strings.Contains(p.Next, "%!") {
		t.Errorf("Next:\n%s", p.Next)
	}
}

func TestRequiredVersion(t *testing.T) {
	mod := []byte("module x\n\nrequire github.com/go-origo/origo/grpc v0.4.0\n\nrequire (\n\tgithub.com/go-origo/origo v0.4.1 // indirect\n)\n")
	if v := requiredVersion(mod, "github.com/go-origo/origo"); v != "v0.4.1" {
		t.Errorf("root: %q", v)
	}
	if v := requiredVersion(mod, "github.com/go-origo/origo/grpc"); v != "v0.4.0" {
		t.Errorf("grpc: %q", v)
	}
	if got := goGet(mod, "github.com/go-origo/origo/hash"); got != "go get github.com/go-origo/origo/hash@v0.4.1" {
		t.Errorf("goGet: %q", got)
	}
}

func TestAddDrive(t *testing.T) {
	dir := t.TempDir()
	for name, body := range map[string]string{
		"config/origo.go": "package config\n\nimport \"github.com/go-origo/origo\"\n\nvar Origo = origo.Config{}\n",
		"go.mod":          "module x\n\nrequire github.com/go-origo/origo v0.4.1\n",
	} {
		path := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	const get = "go get github.com/go-origo/origo/drive@v0.4.1"
	const guide = "drive: call drive.Put, drive.Get or drive.Disk(name) on the invocation ctx from a command; DRIVE_DRIVER, DRIVE_ROOT and DRIVE_* variables configure it."
	for _, present := range []bool{false, true} {
		if present {
			mod := "module x\n\nrequire (\n\tgithub.com/go-origo/origo v0.4.1\n\tgithub.com/go-origo/origo/drive v0.4.1\n)\n"
			if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte(mod), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		p, err := NewAdd(Module{Root: dir, Path: "x"}, []string{"drive"})
		if err != nil {
			t.Fatal(err)
		}
		if len(p.Files) != 0 || len(p.Registrations) != 0 {
			t.Errorf("drive plans changes: %+v %+v", p.Files, p.Registrations)
		}
		if !strings.Contains(p.Next, guide) || strings.Contains(p.Next, get) == present {
			t.Errorf("present=%t Next:\n%s", present, p.Next)
		}
	}
}

// TestAddAndMakeTestBuild adds channels to a new CLI app, writes a command and
// a stream command, generates their tests with make:test, and runs them.
func TestAddAndMakeTestBuild(t *testing.T) {
	if testing.Short() {
		t.Skip("builds a generated project")
	}
	dir, m := newApp(t, "cli")
	p, err := NewAdd(m, []string{"http", "mcp", "ws", "cron"})
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Register(dir); err != nil {
		t.Fatal(err)
	}
	if err := p.Write(dir); err != nil {
		t.Fatal(err)
	}
	p, err = NewCommand(m, MakeCommand{Ref: "todos.Complete"})
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Write(dir); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(dir, "todos", "complete_test.go")); err != nil {
		t.Fatal(err)
	}
	stream := "package todos\n\nimport (\n\t\"context\"\n\n\t\"github.com/go-origo/origo/core\"\n)\n\n" +
		"// Count counts to three.\nfunc Count(_ context.Context, _ core.NoInput, s *core.Stream[int]) core.NoErrors {\n" +
		"\tfor i := range 3 {\n\t\tif err := s.Send(i); err != nil {\n\t\t\treturn nil\n\t\t}\n\t}\n\treturn nil\n}\n"
	if err := os.WriteFile(filepath.Join(dir, "todos", "count.go"), []byte(stream), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, mt := range []MakeTest{{Ref: "todos.Complete"}, {Ref: "todos.Count", Channels: []string{"http", "cli"}}} {
		p, err := NewTest(m, mt)
		if err != nil {
			t.Fatal(err)
		}
		if err := p.Write(dir); err != nil {
			t.Fatal(err)
		}
	}
	goCmd(t, dir, "mod", "tidy")
	goCmd(t, dir, "vet", "./...")
	goCmd(t, dir, "test", "-count=1", "./...")
}

func TestAddMail(t *testing.T) {
	dir, m := newApp(t, "cli")
	mod := filepath.Join(dir, "go.mod")
	for _, tc := range []struct {
		body    string
		wantGet bool
	}{
		{"module example.com/demo\n\nrequire github.com/go-origo/origo v0.3.0\n", true},
		{"module example.com/demo\n\nrequire (\n github.com/go-origo/origo v0.3.0\n github.com/go-origo/origo/mail v0.3.0\n)\n", false},
	} {
		if err := os.WriteFile(mod, []byte(tc.body), 0600); err != nil {
			t.Fatal(err)
		}
		p, err := NewAdd(m, []string{"mail"})
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(p.Next, "go get github.com/go-origo/origo/mail@v0.3.0") != tc.wantGet || !strings.Contains(p.Next, "mail.Send(ctx, msg)") {
			t.Fatalf("next: %s", p.Next)
		}
	}
}
