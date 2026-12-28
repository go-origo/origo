package scaffold

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func repoRoot(t *testing.T) string {
	t.Helper()
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	return root
}

// depsEnv enables the generated projects that need modules other than origo
// (db: pgx and goose; sqlite: modernc.org/sqlite; grpc: grpc-go), which go mod tidy downloads with their
// test dependencies. test-workspace.sh sets it; without it, the projects use
// the root module only and build offline.
const depsEnv = "ORIGO_TEST_GENERATED_DEPS"

func needsDeps(t *testing.T, with []string) {
	t.Helper()
	if os.Getenv(depsEnv) == "" && (slices.Contains(with, "db") || slices.Contains(with, "sqlite") || slices.Contains(with, "grpc")) {
		t.Skipf("downloads pgx, goose, modernc.org/sqlite or grpc-go: set %s=1 (just test-workspace does)", depsEnv)
	}
}

// goCmd runs the go command in dir outside any workspace, so a generated
// project builds from the checkout. It is offline unless depsEnv is set.
func goCmd(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "go", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GOWORK=off", "GOFLAGS=-mod=mod", "GOTOOLCHAIN=local")
	if os.Getenv(depsEnv) == "" {
		cmd.Env = append(cmd.Env, "GOPROXY=off")
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("go %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return string(out)
}

// golden compares got with testdata/new/<name>.golden.
func golden(t *testing.T, name, got string) {
	t.Helper()
	file := filepath.Join("testdata", "new", name+".golden")
	if *update {
		if err := os.MkdirAll(filepath.Dir(file), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte(got), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	if got != strings.ReplaceAll(string(want), "\r\n", "\n") {
		t.Errorf("not %s; go test -run TestNewProjectGolden -update rewrites it. Got:\n%s", file, got)
	}
}

// TestNewProjectGolden compares the whole minimal app, which stays as it is, and the files
// of the others.
func TestNewProjectGolden(t *testing.T) {
	for _, c := range []struct {
		name string
		p    Project
		run  string
	}{
		{"minimal", Project{Minimal: true}, "mod tidy"},
		{"preset", Project{}, "get github.com/go-origo/origo/hash@v0.5.0 github.com/go-origo/origo/cache@v0.5.0 github.com/go-origo/origo/mail@v0.5.0 " +
			"github.com/go-origo/origo/drive@v0.5.0 github.com/go-origo/origo/session@v0.5.0 github.com/go-origo/origo/session/database@v0.5.0 github.com/go-origo/origo/auth@v0.5.0\nmod tidy"},
		{"sqlite_auth_mail", Project{With: []string{"sqlite", "auth", "mail"}}, "get github.com/go-origo/origo/hash@v0.5.0 github.com/go-origo/origo/mail@v0.5.0 " +
			"github.com/go-origo/origo/session@v0.5.0 github.com/go-origo/origo/session/database@v0.5.0 github.com/go-origo/origo/auth@v0.5.0 github.com/go-origo/origo/cache@v0.5.0\nmod tidy"},
	} {
		c.p.Name, c.p.Module, c.p.Version, c.p.Now = "demo", "example.com/demo", "v0.5.0", addNow
		p, err := NewProject(c.p)
		if err != nil {
			t.Fatal(err)
		}
		var got strings.Builder
		p.Print(&got)
		if c.p.Minimal {
			for _, f := range p.sorted() {
				got.WriteString("\n-- " + f.Path + " --\n" + string(f.Body))
			}
		}
		golden(t, c.name, got.String())
		var run []string
		for _, args := range p.Run {
			run = append(run, strings.Join(args, " "))
		}
		if got := strings.Join(run, "\n"); got != c.run {
			t.Errorf("%s: go commands:\n%s", c.name, got)
		}
		files := planned(p)
		if env, ok := files[".env"]; ok == c.p.Minimal || ok && !generatedKey.MatchString(env) || generatedKey.MatchString(files[".env.example"]) {
			t.Errorf("%s: .env:\n%s", c.name, generatedKey.ReplaceAllString(env, "$1(generated)"))
		}
	}
}

// installed writes the app of p and installs its modules.
func installed(t *testing.T, p Project) string {
	t.Helper()
	p.Name, p.Module, p.Replace, p.Now = "demo", "example.com/demo", repoRoot(t), addNow
	plan, err := NewProject(p)
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(t.TempDir(), "demo")
	if err := plan.Write(dir); err != nil {
		t.Fatal(err)
	}
	install(t, dir, plan)
	return dir
}

func TestNewProjectBuilds(t *testing.T) {
	if testing.Short() {
		t.Skip("builds generated projects")
	}
	for _, with := range [][]string{nil, {"cli"}, {"http", "cli", "mcp", "ws", "cron"}, {"mcp"}, {"ws"}, {"http", "mail", "drive", "session", "cache", "hash"}, {"http", "db", "grpc"}, {"http", "sqlite"}} {
		t.Run(strings.Join(with, ","), func(t *testing.T) {
			needsDeps(t, with)
			t.Parallel()
			builds(t, installed(t, Project{With: with, Minimal: with == nil}))
		})
	}
}

// TestNewAccountsBuilds registers and logs users in, over HTTP, in the apps with auth, and
// migrates the file their .env names.
func TestNewAccountsBuilds(t *testing.T) {
	if testing.Short() {
		t.Skip("builds generated projects")
	}
	needsDeps(t, []string{"db"})
	for name, with := range map[string][]string{"preset": nil, "sqlite,auth,mail": {"sqlite", "auth", "mail"}} {
		t.Run(name, func(t *testing.T) {
			dir := installed(t, Project{With: with})
			if out := builds(t, dir); !strings.Contains(out, "--- PASS: TestAccounts") {
				t.Errorf("the accounts test did not run:\n%s", out)
			}
			if out := goCmd(t, dir, "run", ".", "migrate", "--yes"); !strings.Contains(out, `"target": "sqlite://storage/app.db"`) || !strings.Contains(out, "_create_users_table") {
				t.Errorf("migrate:\n%s", out)
			}
			if _, err := os.Stat(filepath.Join(dir, "storage", "app.db")); err != nil {
				t.Error(err)
			}
			if dsn := os.Getenv("ORIGO_TEST_POSTGRES_DSN"); dsn != "" && with == nil {
				t.Setenv("DATABASE_URL", dsn)
				goCmd(t, dir, "test", "-count=1", "./accounts")
			}
			// The app still starts with what the generators register: each command says who
			// may call it.
			m := Module{Root: dir, Path: "example.com/demo"}
			for _, plan := range []func() (*Plan, error){
				func() (*Plan, error) { return NewCommand(m, MakeCommand{Ref: "reports.Send"}) },
				func() (*Plan, error) {
					return NewResource(m, MakeResource{Name: "Order", Channels: []string{"http", "cli"}, Now: addNow})
				},
				func() (*Plan, error) {
					return NewResource(m, MakeResource{Name: "Notice", Channels: []string{"http"}, Shared: true, Now: addNow})
				},
			} {
				p, err := plan()
				if err != nil {
					t.Fatal(err)
				}
				if err := errors.Join(p.Register(dir), p.Write(dir)); err != nil {
					t.Fatal(err)
				}
			}
			t.Setenv("DATABASE_URL", "")
			if out := builds(t, dir); !strings.Contains(out, "--- PASS: TestOrderCommands") || !strings.Contains(out, "--- PASS: TestNoticeCommands") {
				t.Errorf("the tests of the resources did not run:\n%s", out)
			}
			_ = os.Unsetenv("DATABASE_URL") // the file of .env again
			// .env says APP_ENV=local, where migrate does not ask and migrate:fresh may run.
			if out := goCmd(t, dir, "run", ".", "migrate"); !strings.Contains(out, "_create_orders_table") {
				t.Errorf("migrate:\n%s", out)
			}
			if out := goCmd(t, dir, "run", ".", "migrate:fresh", "--yes"); !strings.Contains(out, "_create_users_table") || !strings.Contains(out, "_create_orders_table") {
				t.Errorf("migrate:fresh:\n%s", out)
			}
		})
	}
}
