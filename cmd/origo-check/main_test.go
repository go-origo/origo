package main

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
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

	"github.com/go-origo/origo/core"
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

func RegisteredStream(_ context.Context, _ In, _ *core.Stream[Out]) core.NoErrors {
	return nil
}

func OrphanStream(_ context.Context, _ In, _ *core.Stream[Out]) core.NoErrors {
	return nil
}
`,
				"cmds/cmds_test.go": `package cmds

import (
	"context"
	"testing"

	"github.com/go-origo/origo/core"
)

func TestIgnoredFile(_ *testing.T) {}

func TestHelperNotFlagged(_ context.Context, _ In) (Out, core.NoErrors) {
	return Out{}, nil
}
`,
				"main.go": `package main

import (
	"example.com/testapp/cmds"
	"github.com/go-origo/origo/core"
)

func main() {
	app := new(core.App)
	svc := &cmds.Service{}
	app.HTTP("GET /fn").Command(cmds.RegisteredFunc)
	app.HTTP("GET /method").Command(svc.RegisteredMethod)
	app.WS("stream").Stream(cmds.RegisteredStream)
}
`,
			},
			want: []string{
				"cmds/cmds.go:19: unregistered origo command OrphanFunc",
				"cmds/cmds.go:27: unregistered origo command OrphanMethod",
				"cmds/cmds.go:35: unregistered origo command OrphanStream",
			},
		},
		{
			name: "resolver middleware ignore comment and unexported helpers not flagged",
			files: map[string]string{
				"ext/ext.go": `package ext

import (
	"context"

	"github.com/go-origo/origo/core"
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

//origo:ignore unregistered
func DocIgnored(_ context.Context, _ core.NoInput) (core.NoOutput, AliasErr) {
	return core.NoOutput{}, nil
}

func InlineIgnored(_ context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) { //origo:ignore unregistered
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
	"time"

	"github.com/go-origo/origo/core"
)

type CustomExt[S any] struct{ core.Ext[S] }

func (c *CustomExt[S]) Custom() *S { return c.Set("custom", true) }

type MyApp struct {
	core.Core[MyApp]
	CustomExt[MyApp]
}

func mw(ctx context.Context, _ core.NoInput, next core.Next) core.NoErrors { return next(ctx) }
func bh(ctx context.Context, _ core.NoInput) (context.Context, core.NoErrors) { return ctx, nil }
func cmd(context.Context, core.NoInput) (core.NoOutput, core.NoErrors)      { return core.NoOutput{}, nil }
func AuthSub(context.Context, core.NoInput) (core.NoOutput, core.NoErrors)  { return core.NoOutput{}, nil }

var subEvent = core.Event[core.NoInput]("todo.created")

func setup() {
	app := new(MyApp)

	// Valid chains
	v1 := app.HTTP("/v1").Branch()
	v1.HTTP("GET /ok").CLI("ok").MCP("ok").Cron("@every 1m").Before(bh).Timeout(time.Second).Doc(core.Doc{Summary: "ok"}).Command(cmd)
	app.HTTP("GET /raw").Handler(http.NotFoundHandler())
	app.WS("todo.created").Subscribe(subEvent, AuthSub)
	app.On(subEvent).Command(cmd)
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
	app.Before(bh)
	app.Timeout(time.Second)
	app.On(subEvent)
	app.HTTP("GET /ext").Custom()
	app.Chain(func(chain *core.App) {
		chain.With(mw)
	})
}
`,
			},
			want: []string{
				"app.go:45: unclosed origo chain (missing .Command, .Stream, .Branch, or .Handler)",
				"app.go:46: unclosed origo chain (missing .Command, .Stream, .Branch, or .Handler)",
				"app.go:49: unclosed origo chain (missing .Command, .Stream, .Branch, or .Handler)",
				"app.go:50: unclosed origo chain (missing .Command, .Stream, .Branch, or .Handler)",
				"app.go:51: unclosed origo chain (missing .Command, .Stream, .Branch, or .Handler)",
				"app.go:52: unclosed origo chain (missing .Command, .Stream, .Branch, or .Handler)",
				"app.go:53: unclosed origo chain (missing .Command, .Stream, .Branch, or .Handler)",
				"app.go:54: unclosed origo chain (missing .Command, .Stream, .Branch, or .Handler)",
				"app.go:55: unclosed origo chain (missing .Command, .Stream, .Branch, or .Handler)",
				"app.go:56: unclosed origo chain (missing .Command, .Stream, .Branch, or .Handler)",
				"app.go:57: unclosed origo chain (missing .Command, .Stream, .Branch, or .Handler)",
			},
		},
		{
			name: "generics and deterministic file line sorting",
			files: map[string]string{
				"z_cmds.go": `package main

import (
	"context"

	"github.com/go-origo/origo/core"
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

	"github.com/go-origo/origo/core"
)

func FirstUnregistered(_ context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
	return core.NoOutput{}, nil
}

func setupRoutes() {
	app := new(core.App)
	repo := &Repo[string]{}
	app.HTTP("GET /fetch").Command(repo.Fetch)
	app.HTTP("POST /gen").Command(GenericCmd[string])
	app.HTTP("GET /dangling")
}
`,
			},
			want: []string{
				"a_routes.go:9: unregistered origo command FirstUnregistered",
				"a_routes.go:18: unclosed origo chain (missing .Command, .Stream, .Branch, or .Handler)",
				"z_cmds.go:16: unregistered origo command UnusedFetch",
				"z_cmds.go:25: unregistered origo command UnusedSecond",
			},
		},
		{
			name: "discarded branch and ignore unclosed",
			files: map[string]string{
				"app.go": `package main

import (
	"context"

	"github.com/go-origo/origo/core"
)

func cmd(context.Context, core.NoInput) (core.NoOutput, core.NoErrors) { return core.NoOutput{}, nil }

func setup() {
	app := new(core.App)
	v1 := app.HTTP("/v1").Branch()
	v1.HTTP("GET /a").Command(cmd)
	app.HTTP("/v2").Branch()
	app.HTTP("/v3").CLI("v3").Branch()
	//origo:ignore unclosed: built by a plugin later
	app.HTTP("GET /later")
	app.HTTP("/v4").Branch() //origo:ignore unclosed
	app.HTTP("GET /still") //origo:ignore unregistered
}
`,
			},
			want: []string{
				"app.go:15: discarded origo branch (assign the result of .Branch() or chain from it)",
				"app.go:16: discarded origo branch (assign the result of .Branch() or chain from it)",
				"app.go:20: unclosed origo chain (missing .Command, .Stream, .Branch, or .Handler)",
			},
		},
		{
			name: "returning a core.Result call as error",
			files: map[string]string{
				"wrap.go": `package main

import (
	"context"

	"github.com/go-origo/origo/core"
)

type In struct{ Name string ` + "`json:\"name\"`" + ` }
type Missing struct{ core.NotFound[Missing] }

func direct[O any, A core.Failure](ctx context.Context, f func(context.Context, In) (O, core.Err[A])) (O, error) {
	return f(ctx, In{})
}

func inClosure[A core.Failure](f func() (int, core.Err[A])) func() (int, error) {
	return func() (int, error) {
		return f()
	}
}

func viaLocal[O any, A core.Failure](ctx context.Context, f func(context.Context, In) (O, core.Err[A])) (O, error) {
	out, failed := f(ctx, In{})
	return out, failed
}

func single[A core.Failure](f func() core.Err[A]) error {
	return f()
}

func keepsResult[O any, A core.Failure](f func() (O, core.Err[A])) (O, core.Err[A]) {
	return f()
}

func concrete(f func() (int, core.Err[Missing])) (int, error) {
	return f()
}

func cmd(context.Context, In) (string, core.Err[Missing]) { return "", nil }

func main() {
	ctx := context.Background()
	_, _ = direct(ctx, cmd)
	_, _ = viaLocal(ctx, cmd)
	_, _ = inClosure(func() (int, core.Err[Missing]) { return 0, nil })()
	_ = single(func() core.Err[Missing] { return nil })
	_, _ = keepsResult(func() (int, core.Err[Missing]) { return 0, nil })
	_, _ = concrete(func() (int, core.Err[Missing]) { return 0, nil })
}
`,
			},
			want: []string{
				"wrap.go:13: returns a core.Result call as error, which breaks error identity on Go 1.27.4: assign it to a local first",
				"wrap.go:18: returns a core.Result call as error, which breaks error identity on Go 1.27.4: assign it to a local first",
			},
		},
		{
			name: "reentrant Build calls inside build hooks",
			files: map[string]string{
				"hooks/hooks.go": `package hooks

import (
	"errors"

	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/openapi"
	"github.com/go-origo/origo/web"
)

func Setup(app *core.App) {
	app.OnBuild(func(info *core.Info) error {
		if len(app.Commands()) == 0 {
			return errors.New("no commands")
		}
		return nil
	})
	app.OnOpenAPI(func(*openapi.Document) {
		_, _ = web.Spec(app)
	})
	app.OnBuild(func(info *core.Info) error {
		_ = app.Build()
		return nil
	})
	app.OnBuild(func(info *core.Info) error {
		if info.String() == "" {
			return errors.New("missing doc")
		}
		return nil
	})
	_ = app.Build()
	_ = app.Commands()
}
`,
			},
			want: []string{
				"hooks/hooks.go:13: calls Build, Commands, or web.Spec inside an OnBuild/OnOpenAPI hook, which deadlocks: use the hook's argument instead",
				"hooks/hooks.go:19: calls Build, Commands, or web.Spec inside an OnBuild/OnOpenAPI hook, which deadlocks: use the hook's argument instead",
				"hooks/hooks.go:22: calls Build, Commands, or web.Spec inside an OnBuild/OnOpenAPI hook, which deadlocks: use the hook's argument instead",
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

func TestAnalyzeTodoApp(t *testing.T) {
	t.Parallel()

	diags, err := analyze(context.Background(), filepath.Join(repoRoot(t), "examples"), "./todoapp/...")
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

func TestAnalyzeCgo(t *testing.T) {
	t.Parallel()
	if out, err := exec.Command("go", "env", "CGO_ENABLED").Output(); err != nil || strings.TrimSpace(string(out)) != "1" {
		t.Skip("cgo is disabled")
	}
	dir := setupTempModule(t, map[string]string{
		"main.go": `package main

// int answer(void) { return 42; }
import "C"

import (
	"context"

	"github.com/go-origo/origo/core"
)

func Answer(context.Context, core.NoInput) (int, core.NoErrors) { return int(C.answer()), nil }

func Orphan(context.Context, core.NoInput) (core.NoOutput, core.NoErrors) { return core.NoOutput{}, nil }

func main() {
	new(core.App).CLI("answer").Command(Answer)
}
`,
	})
	diags, err := analyze(context.Background(), dir, "./...")
	if err != nil {
		t.Fatalf("analyze: %v", err)
	}
	if len(diags) != 1 || diags[0].String() != "main.go:14: unregistered origo command Orphan" {
		t.Fatalf("diagnostics = %v", diags)
	}
}
