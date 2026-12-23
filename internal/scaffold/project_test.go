package scaffold

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/go-origo/origo/internal/check"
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

func TestNewProjectBuilds(t *testing.T) {
	if testing.Short() {
		t.Skip("builds generated projects")
	}
	for _, with := range [][]string{nil, {"cli"}, {"http", "cli", "mcp", "ws", "cron"}, {"mcp"}, {"ws"}, {"http", "db", "grpc"}, {"http", "sqlite"}} {
		t.Run(strings.Join(with, ","), func(t *testing.T) {
			needsDeps(t, with)
			t.Parallel()
			plan, err := NewProject(Project{Name: "demo", Module: "example.com/demo", Replace: repoRoot(t), With: with})
			if err != nil {
				t.Fatal(err)
			}
			dir := filepath.Join(t.TempDir(), "demo")
			if err := plan.Write(dir); err != nil {
				t.Fatal(err)
			}
			goCmd(t, dir, "mod", "tidy")
			goCmd(t, dir, "vet", "./...")
			goCmd(t, dir, "test", "-count=1", "./...")
			diags, err := check.Analyze(t.Context(), dir, "./...")
			if err != nil || len(diags) > 0 {
				t.Fatalf("origo check: %v %v", diags, err)
			}
		})
	}
}
