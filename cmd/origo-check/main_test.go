package main

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"testing"
)

func repoRoot(t *testing.T) string {
	t.Helper()
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatalf("resolve repo root: %v", err)
	}
	return root
}

func setupTempModule(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	root := repoRoot(t)
	goMod := fmt.Sprintf("module example.com/testapp\n\ngo 1.27\n\nrequire github.com/go-origo/origo v0.0.0\n\nreplace github.com/go-origo/origo => %s\n", strconv.Quote(root))
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte(goMod), 0o600); err != nil {
		t.Fatalf("write go.mod: %v", err)
	}
	for rel, content := range files {
		full := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o750); err != nil {
			t.Fatalf("mkdir %s: %v", rel, err)
		}
		if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
			t.Fatalf("write %s: %v", rel, err)
		}
	}
	return dir
}

func TestRunCLI(t *testing.T) {
	t.Parallel()

	cleanDir := setupTempModule(t, map[string]string{
		"main.go": `package main

import (
	"context"

	"github.com/go-origo/origo/core"
)

func Ping(context.Context, core.NoInput) (core.NoOutput, core.NoErrors) {
	return core.NoOutput{}, nil
}

func main() {
	app := new(core.App)
	app.HTTP("GET /ping").Command(Ping)
}
`,
	})
	var cleanErr bytes.Buffer
	if code := run(context.Background(), nil, cleanDir, &cleanErr); code != 0 {
		t.Fatalf("clean run exit code = %d, want 0 (stderr=%q)", code, cleanErr.String())
	}
	if cleanErr.Len() != 0 {
		t.Fatalf("clean run stderr = %q, want empty", cleanErr.String())
	}

	dirtyDir := setupTempModule(t, map[string]string{
		"main.go": `package main

import (
	"context"

	"github.com/go-origo/origo/core"
)

func Orphan(context.Context, core.NoInput) (core.NoOutput, core.NoErrors) {
	return core.NoOutput{}, nil
}

func main() {
	app := new(core.App)
	app.HTTP("GET /unclosed")
}
`,
	})
	var dirtyErr bytes.Buffer
	if code := run(context.Background(), nil, dirtyDir, &dirtyErr); code != 1 {
		t.Fatalf("dirty run exit code = %d, want 1 (stderr=%q)", code, dirtyErr.String())
	}
	want := "main.go:9: unregistered origo command Orphan\nmain.go:15: unclosed origo chain (missing .Command, .Stream, .Branch, or .Handler)\n"
	if dirtyErr.String() != want {
		t.Fatalf("dirty run stderr:\ngot:\n%s\nwant:\n%s", dirtyErr.String(), want)
	}

	var helpOut bytes.Buffer
	if code := run(context.Background(), []string{"-h"}, cleanDir, &helpOut); code != 0 {
		t.Fatalf("help run exit code = %d, want 0 (stderr=%q)", code, helpOut.String())
	}
}
