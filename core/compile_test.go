package core_test

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/go-origo/origo/cli"
	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/channel"
	"github.com/go-origo/origo/mcp"
	"github.com/go-origo/origo/openapi"
	"github.com/go-origo/origo/web"
)

type CompileAuth[S any] struct{ core.Ext[S] }
type CompileAudit[S any] struct{ core.Ext[S] }

func (e *CompileAuth[S]) RequireLogin() *S { return e.Set("login", true) }
func (e *CompileAudit[S]) Audit() *S       { return e.Set("audit", true) }

type compileApp struct {
	core.Core[compileApp]
	CompileAuth[compileApp]
	CompileAudit[compileApp]
}

type compileInput struct {
	Name string `json:"name"`
}

type compileText string

func (v *compileText) UnmarshalText(text []byte) error {
	*v = compileText(text)
	return nil
}

type compileService struct{}

func (compileService) Create(_ context.Context, in compileInput) (string, core.NoErrors) {
	return in.Name, nil
}

func compileVersion(context.Context, core.NoInput) (string, core.NoErrors) {
	return "v0.4", nil
}

func compileFactory(value string) func(context.Context, core.NoInput) (string, core.NoErrors) {
	return func(context.Context, core.NoInput) (string, core.NoErrors) { return value, nil }
}

func compileEcho[T any](_ context.Context, in T) (T, core.NoErrors) { return in, nil }

type (
	compileInvalid struct{ core.Invalid[compileInvalid] }
	compileLogin   struct {
		core.Unauthenticated[compileLogin]
	}
	compileForbidden struct {
		core.Forbidden[compileForbidden]
	}
	compileMissing struct {
		core.NotFound[compileMissing]
	}
	compileConflict struct {
		core.Conflict[compileConflict]
	}
	compileLimited     struct{ core.Limited[compileLimited] }
	compileUnavailable struct {
		core.Unavailable[compileUnavailable]
	}
	compileTimeout struct{ core.Timeout[compileTimeout] }
)

func TestCommandFormsCompile(t *testing.T) {
	app := core.New(channel.Key{}, compileApp{}, web.New(web.Config{}), cli.New(cli.Config{}), mcp.New(mcp.Config{}))
	pass := func(ctx context.Context, _ core.NoInput, next core.Next) core.NoErrors {
		return next(ctx)
	}
	svc := compileService{}
	branch := app.HTTP("/api").CLI("app").MCP("app").RequireLogin().Audit().
		Set("scope", "test").
		Chain(func(a *core.App) { a.With(pass) }).
		With(pass).WithHTTP(pass).WithCLI(pass).WithMCP(pass).Branch()
	create := branch.HTTP("POST /items").CLI("create").MCP("create").Doc(core.Doc{Summary: "Compile example"}).Command(svc.Create)
	app.Command(compileVersion)
	app.Command(compileFactory("factory"))
	app.Command(compileEcho[compileInput])
	app.Command(func(context.Context, core.NoInput) (core.NoOutput, core.NoErrors) {
		return core.NoOutput{}, nil
	})
	app.Resolver("compile", func(context.Context, core.NoInput) (bool, core.NoErrors) { return true, nil })
	app.Type[compileText](core.Schema{Type: "string"})
	app.Rule("compile_rule", func(string, string) error { return nil })
	app.OnBuild(func(*core.Info) error { return nil })
	app.OnOpenAPI(func(*openapi.Document) {})

	app.Command(func(context.Context, core.NoInput) (core.NoOutput, core.Err[compileInvalid]) {
		return core.NoOutput{}, nil
	})
	app.Command(func(context.Context, core.NoInput) (core.NoOutput, core.Err2[compileInvalid, compileLogin]) {
		return core.NoOutput{}, nil
	})
	app.Command(func(context.Context, core.NoInput) (core.NoOutput, core.Err3[compileInvalid, compileLogin, compileForbidden]) {
		return core.NoOutput{}, nil
	})
	app.Command(func(context.Context, core.NoInput) (core.NoOutput, core.Err4[compileInvalid, compileLogin, compileForbidden, compileMissing]) {
		return core.NoOutput{}, nil
	})
	app.Command(func(context.Context, core.NoInput) (core.NoOutput, core.Err5[compileInvalid, compileLogin, compileForbidden, compileMissing, compileConflict]) {
		return core.NoOutput{}, nil
	})
	app.Command(func(context.Context, core.NoInput) (core.NoOutput, core.Err6[compileInvalid, compileLogin, compileForbidden, compileMissing, compileConflict, compileLimited]) {
		return core.NoOutput{}, nil
	})
	app.Command(func(context.Context, core.NoInput) (core.NoOutput, core.Err7[compileInvalid, compileLogin, compileForbidden, compileMissing, compileConflict, compileLimited, compileUnavailable]) {
		return core.NoOutput{}, nil
	})
	app.Command(func(context.Context, core.NoInput) (core.NoOutput, core.Err8[compileInvalid, compileLogin, compileForbidden, compileMissing, compileConflict, compileLimited, compileUnavailable, compileTimeout]) {
		return core.NoOutput{}, nil
	})

	if err := app.Build(); err != nil {
		t.Fatal(err)
	}
	if got, err := create.Call(t.Context(), compileInput{Name: "ada"}); err != nil || got != "ada" {
		t.Fatalf("Create = %q, %v", got, err)
	}
}

func TestInvalidCommandFormsDoNotCompile(t *testing.T) {
	root, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for {
		if _, statErr := os.Stat(filepath.Join(root, "go.mod")); statErr == nil {
			break
		}
		parent := filepath.Dir(root)
		if parent == root {
			t.Fatal("could not locate module root containing go.mod")
		}
		root = parent
	}
	goMod, err := os.ReadFile(filepath.Join(root, "go.mod"))
	if err != nil {
		t.Fatal(err)
	}
	goVersion := regexp.MustCompile(`(?m)^go \S+$`).Find(goMod)
	if goVersion == nil {
		t.Fatal("go.mod is missing its Go version")
	}
	for _, tc := range []struct {
		name, source, diagnostic string
	}{
		{"plain-error", `
func bad(ctx context.Context, in core.NoInput) (string, error) { return "", nil }
func reject() { origo.New(core.App{}, origo.Config{}).Command(bad) }
`, "Result"},
		{"wrong-call-input", `
type WrongInput struct{ Other string }
func reject() { origo.New(core.App{}, origo.Config{}).Command(ok).Call(context.Background(), WrongInput{}) }
`, "as core.NoInput value"},
		{"missing-auth-extension", `
func reject() { origo.New(core.App{}, origo.Config{}).WithAuth() }
`, "WithAuth undefined"},
		{"mismatched-extension", `
type Other struct{ core.Core[Other] }
type Auth[S any] struct{ core.Ext[S] }
func (a *Auth[S]) WithAuth() *S { return a.Set("auth", true) }
type App struct{ core.Core[App]; Auth[Other] }
var _ *App = origo.New(App{}, origo.Config{}).WithAuth()
`, "as *App value"},
		{"external-channel", `
type externalChannel struct{}
func (externalChannel) Name() string { return "external" }
func (externalChannel) Attach(channel.Key, *core.Built) error { return nil }
var _ core.Channel = externalChannel{}
`, "use of internal package"},
		{"with-after-command", `
func reject() { origo.New(core.App{}, origo.Config{}).Command(ok).With(nil) }
`, "With undefined"},
		{"http-after-command", `
func reject() { origo.New(core.App{}, origo.Config{}).Command(ok).HTTP("GET /") }
`, "HTTP undefined"},
		{"sealed-core-new", `
func reject() { core.New(core.App{}) }
`, "not enough arguments in call to core.New"},
		{"ambiguous-failure", `
type Ambiguous struct {
	core.Invalid[Ambiguous]
	core.NotFound[Ambiguous]
}
var _ core.Err[Ambiguous]
`, "ambiguous selector"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			mod := "module example.com/compilecheck\n\n" + string(goVersion) +
				"\n\nrequire github.com/go-origo/origo v0.0.0\nreplace github.com/go-origo/origo => " + strconv.Quote(filepath.ToSlash(root)) + "\n"
			if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte(mod), 0600); err != nil {
				t.Fatal(err)
			}
			source := `package compilecheck
import ("context"; "github.com/go-origo/origo/core")
func ok(context.Context, core.NoInput) (core.NoOutput, core.NoErrors) { return core.NoOutput{}, nil }
`
			if strings.Contains(tc.source, "origo.New") {
				source = strings.Replace(source, "import (", `import ("github.com/go-origo/origo"; `, 1)
			}
			if tc.name == "external-channel" {
				source = strings.Replace(source, "import (", `import ("github.com/go-origo/origo/internal/channel"; `, 1)
			}
			if err := os.WriteFile(filepath.Join(dir, "check.go"), []byte(source+tc.source), 0600); err != nil {
				t.Fatal(err)
			}
			cmd := exec.CommandContext(t.Context(), "go", "build", ".")
			cmd.Dir = dir
			cmd.Env = append(os.Environ(), "GOWORK=off", "GOFLAGS=")
			output, err := cmd.CombinedOutput()
			if _, exited := errors.AsType[*exec.ExitError](err); !exited || !strings.Contains(string(output), tc.diagnostic) {
				t.Fatalf("go build = %v, want diagnostic %q\n%s", err, tc.diagnostic, output)
			}
		})
	}
}
