package scaffold

import (
	"os"
	"os/exec"
	"path/filepath"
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

// goCmd runs the go command in dir, offline and outside any workspace, so a
// generated project builds only from the checkout and the module cache.
func goCmd(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "go", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GOWORK=off", "GOFLAGS=-mod=mod", "GOPROXY=off", "GOTOOLCHAIN=local")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("go %s: %v\n%s", strings.Join(args, " "), err, out)
	}
}

func TestNewProjectBuilds(t *testing.T) {
	if testing.Short() {
		t.Skip("builds generated projects")
	}
	for _, with := range [][]string{nil, {"cli"}, {"http", "cli", "mcp", "ws", "cron"}, {"mcp"}, {"http", "db", "grpc"}} {
		t.Run(strings.Join(with, ","), func(t *testing.T) {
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
