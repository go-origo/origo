package main

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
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
	goMod := fmt.Sprintf("module example.com/testapp\n\ngo 1.27\n\nrequire github.com/gowuwu/gowuwu v0.0.0\n\nreplace github.com/gowuwu/gowuwu => %s\n", strconv.Quote(root))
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

func TestAnalyze(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		files map[string]string
		want  []string
	}{
		{
			name: "unregistered exported function and method",
			files: map[string]string{
				"cmds/cmds.go": `package cmds

import (
	"context"

	"github.com/gowuwu/gowuwu/core"
)

type MyErr struct{ core.NotFound[MyErr] }
type In struct{ Name string ` + "`json:\"name\"`" + ` }
type Out struct{ OK bool ` + "`json:\"ok\"`" + ` }

type Service struct{}

func RegisteredFunc(_ context.Context, _ In) (Out, core.NoErrors) {
	return Out{OK: true}, nil
}

func OrphanFunc(_ context.Context, _ In) (Out, core.NoErrors) {
	return Out{}, nil
}

func (s *Service) RegisteredMethod(_ context.Context, _ In) (Out, core.Err[MyErr]) {
	return Out{OK: true}, nil
}

func (s *Service) OrphanMethod(_ context.Context, _ In) (Out, core.Err[MyErr]) {
	return Out{}, nil
}
`,
				"cmds/cmds_test.go": `package cmds

import (
	"context"
	"testing"

	"github.com/gowuwu/gowuwu/core"
)

func TestIgnoredFile(_ *testing.T) {}

func TestHelperNotFlagged(_ context.Context, _ In) (Out, core.NoErrors) {
	return Out{}, nil
}
`,
				"main.go": `package main

import (
	"example.com/testapp/cmds"
	"github.com/gowuwu/gowuwu/core"
)

func main() {
	app := core.New(core.App{})
	svc := &cmds.Service{}
	app.HTTP("GET /fn").Command(cmds.RegisteredFunc)
	app.HTTP("GET /method").Command(svc.RegisteredMethod)
}
`,
			},
			want: []string{
				"cmds/cmds.go:19: unregistered gowuwu command OrphanFunc",
				"cmds/cmds.go:27: unregistered gowuwu command OrphanMethod",
			},
		},
		{
			name: "resolver middleware ignore comment and unexported helpers not flagged",
			files: map[string]string{
				"ext/ext.go": `package ext

import (
	"context"

	"github.com/gowuwu/gowuwu/core"
)

type User struct{ Name string ` + "`json:\"name\"`" + ` }
type Creds struct{ Token string ` + "`http:\"header=Authorization\"`" + ` }
type AuthErr struct{ core.Unauthenticated[AuthErr] }
type AliasErr = core.Err[AuthErr]

func ResolveUser(_ context.Context, in Creds) (User, core.Err[AuthErr]) {
	return User{Name: in.Token}, nil
}

func RealMiddleware(ctx context.Context, _ core.NoInput, next core.Next) core.NoErrors {
	return next(ctx)
}

//gowuwu:ignore unregistered
func DocIgnored(_ context.Context, _ core.NoInput) (core.NoOutput, AliasErr) {
	return core.NoOutput{}, nil
}

func InlineIgnored(_ context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) { //gowuwu:ignore unregistered
	return core.NoOutput{}, nil
}

func unexportedHelper(_ context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
	return core.NoOutput{}, nil
}

func CommandFactory() func(context.Context, core.NoInput) (core.NoOutput, core.NoErrors) {
	return func(context.Context, core.NoInput) (core.NoOutput, core.NoErrors) {
		return core.NoOutput{}, nil
	}
}

func Setup(app *core.App) {
	app.Resolver("user", ResolveUser)
	app.With(RealMiddleware).
		WithHTTP(RealMiddleware).
		WithCLI(RealMiddleware).
		WithMCP(RealMiddleware).
		WithCron(RealMiddleware).
		Command(unexportedHelper)
	app.Command(CommandFactory())
}
`,
			},
			want: nil,
		},
		{
			name: "unclosed chains and valid chains",
			files: map[string]string{
				"app.go": `package main

import (
	"context"
	"net/http"

	"github.com/gowuwu/gowuwu/core"
)

type CustomExt[S any] struct{ core.Ext[S] }

func (c *CustomExt[S]) Custom() *S { return c.Set("custom", true) }

type MyApp struct {
	core.Core[MyApp]
	CustomExt[MyApp]
}

func mw(ctx context.Context, _ core.NoInput, next core.Next) core.NoErrors { return next(ctx) }
func cmd(context.Context, core.NoInput) (core.NoOutput, core.NoErrors)      { return core.NoOutput{}, nil }

func setup() {
	app := core.New(MyApp{})

	// Valid chains
	v1 := app.HTTP("/v1").Branch()
	v1.HTTP("GET /ok").CLI("ok").MCP("ok").Cron("@every 1m").Doc(core.Doc{Summary: "ok"}).Command(cmd)
	app.HTTP("GET /raw").Handler(http.NotFoundHandler())
	app.Chain(func(chain *core.App) {
		chain.With(mw).WithHTTP(mw)
	}).Command(cmd)

	// Unrelated Set method should not trigger
	h := make(http.Header)
	h.Set("X-Test", "1")

	// Unclosed chains
	app.HTTP("GET /missing")
	app.HTTP("GET /multi").
		CLI("multi").
		Doc(core.Doc{Summary: "multi"})
	app.Set("orphan", 1)
	app.With(mw)
	app.Cron("@every 5m")
	app.WithCron(mw)
	app.HTTP("GET /ext").Custom()
	app.Chain(func(chain *core.App) {
		chain.With(mw)
	})
}
`,
			},
			want: []string{
				"app.go:38: unclosed gowuwu chain (missing .Command, .Branch, or .Handler)",
				"app.go:39: unclosed gowuwu chain (missing .Command, .Branch, or .Handler)",
				"app.go:42: unclosed gowuwu chain (missing .Command, .Branch, or .Handler)",
				"app.go:43: unclosed gowuwu chain (missing .Command, .Branch, or .Handler)",
				"app.go:44: unclosed gowuwu chain (missing .Command, .Branch, or .Handler)",
				"app.go:45: unclosed gowuwu chain (missing .Command, .Branch, or .Handler)",
				"app.go:46: unclosed gowuwu chain (missing .Command, .Branch, or .Handler)",
				"app.go:47: unclosed gowuwu chain (missing .Command, .Branch, or .Handler)",
			},
		},
		{
			name: "generics and deterministic file line sorting",
			files: map[string]string{
				"z_cmds.go": `package main

import (
	"context"

	"github.com/gowuwu/gowuwu/core"
)

type Repo[T any] struct{}

func (r *Repo[T]) Fetch(_ context.Context, _ core.NoInput) (T, core.NoErrors) {
	var zero T
	return zero, nil
}

func (r *Repo[T]) UnusedFetch(_ context.Context, _ core.NoInput) (T, core.NoErrors) {
	var zero T
	return zero, nil
}

func GenericCmd[T any](_ context.Context, in T) (T, core.NoErrors) {
	return in, nil
}

func UnusedSecond(_ context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
	return core.NoOutput{}, nil
}
`,
				"a_routes.go": `package main

import (
	"context"

	"github.com/gowuwu/gowuwu/core"
)

func FirstUnregistered(_ context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
	return core.NoOutput{}, nil
}

func setupRoutes() {
	app := core.New(core.App{})
	repo := &Repo[string]{}
	app.HTTP("GET /fetch").Command(repo.Fetch)
	app.HTTP("POST /gen").Command(GenericCmd[string])
	app.HTTP("GET /dangling")
}
`,
			},
			want: []string{
				"a_routes.go:9: unregistered gowuwu command FirstUnregistered",
				"a_routes.go:18: unclosed gowuwu chain (missing .Command, .Branch, or .Handler)",
				"z_cmds.go:16: unregistered gowuwu command UnusedFetch",
				"z_cmds.go:25: unregistered gowuwu command UnusedSecond",
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := setupTempModule(t, tc.files)
			diags, err := analyze(context.Background(), dir, "./...")
			if err != nil {
				t.Fatalf("analyze: %v", err)
			}
			got := make([]string, len(diags))
			for i, d := range diags {
				got[i] = d.String()
			}
			if !slices.Equal(got, tc.want) {
				t.Fatalf("diagnostics mismatch:\ngot:\n%s\nwant:\n%s",
					strings.Join(got, "\n"),
					strings.Join(tc.want, "\n"))
			}
		})
	}
}

func TestRunCLI(t *testing.T) {
	t.Parallel()

	cleanDir := setupTempModule(t, map[string]string{
		"main.go": `package main

import (
	"context"

	"github.com/gowuwu/gowuwu/core"
)

func Ping(context.Context, core.NoInput) (core.NoOutput, core.NoErrors) {
	return core.NoOutput{}, nil
}

func main() {
	app := core.New(core.App{})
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

	"github.com/gowuwu/gowuwu/core"
)

func Orphan(context.Context, core.NoInput) (core.NoOutput, core.NoErrors) {
	return core.NoOutput{}, nil
}

func main() {
	app := core.New(core.App{})
	app.HTTP("GET /unclosed")
}
`,
	})
	var dirtyErr bytes.Buffer
	if code := run(context.Background(), nil, dirtyDir, &dirtyErr); code != 1 {
		t.Fatalf("dirty run exit code = %d, want 1 (stderr=%q)", code, dirtyErr.String())
	}
	want := "main.go:9: unregistered gowuwu command Orphan\nmain.go:15: unclosed gowuwu chain (missing .Command, .Branch, or .Handler)\n"
	if dirtyErr.String() != want {
		t.Fatalf("dirty run stderr:\ngot:\n%s\nwant:\n%s", dirtyErr.String(), want)
	}

	var helpOut bytes.Buffer
	if code := run(context.Background(), []string{"-h"}, cleanDir, &helpOut); code != 0 {
		t.Fatalf("help run exit code = %d, want 0 (stderr=%q)", code, helpOut.String())
	}
}

func TestAnalyzeTodoApp(t *testing.T) {
	t.Parallel()

	diags, err := analyze(context.Background(), repoRoot(t), "./examples/todoapp/...")
	if err != nil {
		t.Fatalf("analyze todoapp: %v", err)
	}
	if len(diags) != 0 {
		var lines []string
		for _, d := range diags {
			lines = append(lines, d.String())
		}
		t.Fatalf("expected 0 diagnostics on examples/todoapp/..., got:\n%s", strings.Join(lines, "\n"))
	}
}
