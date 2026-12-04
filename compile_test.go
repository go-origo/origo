package gowuwu_test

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

	"github.com/gowuwu/gowuwu"
	"github.com/gowuwu/gowuwu/cli"
	"github.com/gowuwu/gowuwu/mcp"
	"github.com/gowuwu/gowuwu/openapi"
	"github.com/gowuwu/gowuwu/web"
)

type CompileAuth[S any] struct{ gowuwu.Ext[S] }
type CompileAudit[S any] struct{ gowuwu.Ext[S] }

func (e *CompileAuth[S]) RequireLogin() *S { return e.Set("login", true) }
func (e *CompileAudit[S]) Audit() *S       { return e.Set("audit", true) }

type compileApp struct {
	gowuwu.Core[compileApp]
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

func (compileService) Create(_ context.Context, in compileInput) (string, gowuwu.NoErrors) {
	return in.Name, nil
}

func compileVersion(context.Context, gowuwu.NoInput) (string, gowuwu.NoErrors) {
	return "v0.4", nil
}

func compileFactory(value string) func(context.Context, gowuwu.NoInput) (string, gowuwu.NoErrors) {
	return func(context.Context, gowuwu.NoInput) (string, gowuwu.NoErrors) { return value, nil }
}

func compileEcho[T any](_ context.Context, in T) (T, gowuwu.NoErrors) { return in, nil }

type (
	compileInvalid struct{ gowuwu.Invalid[compileInvalid] }
	compileLogin   struct {
		gowuwu.Unauthenticated[compileLogin]
	}
	compileForbidden struct {
		gowuwu.Forbidden[compileForbidden]
	}
	compileMissing struct {
		gowuwu.NotFound[compileMissing]
	}
	compileConflict struct {
		gowuwu.Conflict[compileConflict]
	}
	compileLimited     struct{ gowuwu.Limited[compileLimited] }
	compileUnavailable struct {
		gowuwu.Unavailable[compileUnavailable]
	}
	compileTimeout struct{ gowuwu.Timeout[compileTimeout] }
)

func TestCommandFormsCompile(t *testing.T) {
	app := gowuwu.New(compileApp{}, web.New(web.Config{}), cli.New(cli.Config{}), mcp.New(mcp.Config{}))
	pass := func(ctx context.Context, _ gowuwu.NoInput, next gowuwu.Next) gowuwu.NoErrors {
		return next(ctx)
	}
	svc := compileService{}
	branch := app.HTTP("/api").CLI("app").MCP("app").RequireLogin().Audit().
		Set("scope", "test").
		Chain(func(a *gowuwu.App) { a.With(pass) }).
		With(pass).WithHTTP(pass).WithCLI(pass).WithMCP(pass).Branch()
	create := branch.HTTP("POST /items").CLI("create").MCP("create").Doc(gowuwu.Doc{Summary: "Compile example"}).Command(svc.Create)
	app.Command(compileVersion)
	app.Command(compileFactory("factory"))
	app.Command(compileEcho[compileInput])
	app.Command(func(context.Context, gowuwu.NoInput) (gowuwu.NoOutput, gowuwu.NoErrors) {
		return gowuwu.NoOutput{}, nil
	})
	app.Resolver("compile", func(context.Context, gowuwu.NoInput) (bool, gowuwu.NoErrors) { return true, nil })
	app.Type[compileText](gowuwu.Schema{Type: "string"})
	app.Rule("compile_rule", func(string, string) error { return nil })
	app.OnBuild(func(*gowuwu.Info) error { return nil })
	app.OnOpenAPI(func(*openapi.Document) {})

	app.Command(func(context.Context, gowuwu.NoInput) (gowuwu.NoOutput, gowuwu.Err[compileInvalid]) {
		return gowuwu.NoOutput{}, nil
	})
	app.Command(func(context.Context, gowuwu.NoInput) (gowuwu.NoOutput, gowuwu.Err2[compileInvalid, compileLogin]) {
		return gowuwu.NoOutput{}, nil
	})
	app.Command(func(context.Context, gowuwu.NoInput) (gowuwu.NoOutput, gowuwu.Err3[compileInvalid, compileLogin, compileForbidden]) {
		return gowuwu.NoOutput{}, nil
	})
	app.Command(func(context.Context, gowuwu.NoInput) (gowuwu.NoOutput, gowuwu.Err4[compileInvalid, compileLogin, compileForbidden, compileMissing]) {
		return gowuwu.NoOutput{}, nil
	})
	app.Command(func(context.Context, gowuwu.NoInput) (gowuwu.NoOutput, gowuwu.Err5[compileInvalid, compileLogin, compileForbidden, compileMissing, compileConflict]) {
		return gowuwu.NoOutput{}, nil
	})
	app.Command(func(context.Context, gowuwu.NoInput) (gowuwu.NoOutput, gowuwu.Err6[compileInvalid, compileLogin, compileForbidden, compileMissing, compileConflict, compileLimited]) {
		return gowuwu.NoOutput{}, nil
	})
	app.Command(func(context.Context, gowuwu.NoInput) (gowuwu.NoOutput, gowuwu.Err7[compileInvalid, compileLogin, compileForbidden, compileMissing, compileConflict, compileLimited, compileUnavailable]) {
		return gowuwu.NoOutput{}, nil
	})
	app.Command(func(context.Context, gowuwu.NoInput) (gowuwu.NoOutput, gowuwu.Err8[compileInvalid, compileLogin, compileForbidden, compileMissing, compileConflict, compileLimited, compileUnavailable, compileTimeout]) {
		return gowuwu.NoOutput{}, nil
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
func bad(ctx context.Context, in gowuwu.NoInput) (string, error) { return "", nil }
func reject() { gowuwu.New(gowuwu.App{}).Command(bad) }
`, "Result"},
		{"wrong-call-input", `
type WrongInput struct{ Other string }
func reject() { gowuwu.New(gowuwu.App{}).Command(ok).Call(context.Background(), WrongInput{}) }
`, "as gowuwu.NoInput value"},
		{"missing-auth-extension", `
func reject() { gowuwu.New(gowuwu.App{}).WithAuth() }
`, "WithAuth undefined"},
		{"mismatched-extension", `
type Other struct{ gowuwu.Core[Other] }
type Auth[S any] struct{ gowuwu.Ext[S] }
func (a *Auth[S]) WithAuth() *S { return a.Set("auth", true) }
type App struct{ gowuwu.Core[App]; Auth[Other] }
var _ *App = gowuwu.New(App{}).WithAuth()
`, "as *App value"},
		{"external-channel", `
type externalChannel struct{}
func (externalChannel) Name() string { return "external" }
func (externalChannel) Attach(channel.Key, *gowuwu.Built) error { return nil }
var _ gowuwu.Channel = externalChannel{}
`, "use of internal package"},
		{"with-after-command", `
func reject() { gowuwu.New(gowuwu.App{}).Command(ok).With(nil) }
`, "With undefined"},
		{"http-after-command", `
func reject() { gowuwu.New(gowuwu.App{}).Command(ok).HTTP("GET /") }
`, "HTTP undefined"},
		{"ambiguous-failure", `
type Ambiguous struct {
	gowuwu.Invalid[Ambiguous]
	gowuwu.NotFound[Ambiguous]
}
var _ gowuwu.Err[Ambiguous]
`, "ambiguous selector"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			mod := "module example.com/compilecheck\n\n" + string(goVersion) +
				"\n\nrequire github.com/gowuwu/gowuwu v0.0.0\nreplace github.com/gowuwu/gowuwu => " + strconv.Quote(filepath.ToSlash(root)) + "\n"
			if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte(mod), 0600); err != nil {
				t.Fatal(err)
			}
			source := `package compilecheck
import ("context"; "github.com/gowuwu/gowuwu")
func ok(context.Context, gowuwu.NoInput) (gowuwu.NoOutput, gowuwu.NoErrors) { return gowuwu.NoOutput{}, nil }
`
			if tc.name == "external-channel" {
				source = strings.Replace(source, "import (", `import ("github.com/gowuwu/gowuwu/internal/channel"; `, 1)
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
