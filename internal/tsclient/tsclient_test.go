package tsclient_test

import (
	"bytes"
	"flag"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/boot"
	"github.com/go-origo/origo/internal/channel"
	"github.com/go-origo/origo/internal/manifest"
	"github.com/go-origo/origo/internal/tsclient"
	"github.com/go-origo/origo/internal/tsclient/testdata/shapes"
	"github.com/go-origo/origo/internal/tsclient/testdata/todos"
	"github.com/go-origo/origo/web"
)

var update = flag.Bool("update", false, "rewrite the golden files")

var apps = map[string]func(*core.App){"todos": todos.Routes, "shapes": shapes.Routes}

// build returns the app of routes and its manifest, as origo reads it.
func build(t *testing.T, routes func(*core.App)) (*core.App, *manifest.Manifest) {
	t.Helper()
	app := boot.New(core.App{}, web.New(web.Config{}))
	routes(app)
	built, err := app.BuiltApp(channel.Key{})
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if err := manifest.Build(manifest.Source{Built: built}).Encode(&buf); err != nil {
		t.Fatal(err)
	}
	m, err := manifest.Decode(&buf)
	if err != nil {
		t.Fatal(err)
	}
	return app, m
}

func TestGolden(t *testing.T) {
	for name, routes := range apps {
		t.Run(name, func(t *testing.T) {
			_, m := build(t, routes)
			got, err := tsclient.Generate(m)
			if err != nil {
				t.Fatal(err)
			}
			path := filepath.Join("testdata", name+".ts")
			if *update {
				if err := os.WriteFile(path, got, 0o644); err != nil {
					t.Fatal(err)
				}
			}
			want, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(got, want) {
				t.Errorf("%s is out of date: run go test ./internal/tsclient -run TestGolden -update and read the diff\n%s", path, got)
			}
			for _, left := range []string{"/hidden", "/leave", "/raw", "sid", "debug"} {
				if strings.Contains(string(got), left) {
					t.Errorf("the client holds %q", left)
				}
			}
		})
	}
}

func TestGenerateErrors(t *testing.T) {
	http := func(method, address string) map[string]manifest.Binding {
		return map[string]manifest.Binding{"http": {Method: method, Address: address}}
	}
	for _, tc := range []struct {
		name     string
		commands []*manifest.Command
		want     []string
	}{
		{"literal", []*manifest.Command{{At: "routes.go:9", Bindings: http("GET", "/health")}},
			[]string{"routes.go:9 (GET /health): a function literal has no name", "OperationID"}},
		{"same name", []*manifest.Command{
			{At: "routes.go:7", Func: "x/todos.Service.Create", Bindings: http("POST", "/todos")},
			{At: "admin.go:3", Func: "x/admin/todos.Create", Bindings: http("POST", "/admin/todos")},
		}, []string{"routes.go:7 (POST /todos) and admin.go:3 (POST /admin/todos) are both client.todos.create", "OperationID"}},
		{"name of a package", []*manifest.Command{
			{At: "routes.go:7", Func: "x/todos.Create", Bindings: http("POST", "/todos")},
			{At: "routes.go:8", OperationID: "todos", Bindings: http("GET", "/x")},
		}, []string{"routes.go:8 (GET /x) is client.todos, which is also the package of routes.go:7"}},
		{"header like a field", []*manifest.Command{{
			At: "a.go:1", Func: "x/a.B", Bindings: http("GET", "/x"),
			Inputs: map[string]*manifest.Input{"http": {
				Schema:  &manifest.Schema{Properties: map[string]*manifest.Schema{"ETag": {Type: "string"}}},
				Outside: []manifest.Outside{{Kind: "header", Name: "ETag"}},
			}},
		}}, []string{`a.go:1 (GET /x): the header "ETag"`}},
		{"no HTTP command", []*manifest.Command{{At: "a.go:1", Func: "x/a.B", Bindings: map[string]manifest.Binding{"cli": {Address: "x"}}}},
			[]string{"no HTTP command"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := tsclient.Generate(&manifest.Manifest{Revision: manifest.Revision, Commands: tc.commands})
			for _, want := range tc.want {
				if err == nil || !strings.Contains(err.Error(), want) {
					t.Errorf("error %v, want %q", err, want)
				}
			}
		})
	}
}

// A command reads Authorization only where the app takes tokens, which a setting may decide:
// the client is the same.
func TestGenerateWithoutAuthorization(t *testing.T) {
	client := func(outside ...manifest.Outside) string {
		src, err := tsclient.Generate(&manifest.Manifest{Revision: manifest.Revision, Commands: []*manifest.Command{{
			At: "a.go:1", Func: "x/accounts.Me", Bindings: map[string]manifest.Binding{"http": {Method: "GET", Address: "/me"}},
			Inputs: map[string]*manifest.Input{"http": {Schema: &manifest.Schema{Type: "object"}, Outside: outside}},
		}}})
		if err != nil {
			t.Fatal(err)
		}
		return string(src)
	}
	without := client()
	if with := client(manifest.Outside{Kind: "header", Name: "authorization"}); with != without {
		t.Errorf("with tokens the client is another one:\n%s", with)
	}
	if other := client(manifest.Outside{Kind: "header", Name: "X-Trace"}); !strings.Contains(other, `"X-Trace"?: string`) || !strings.Contains(other, "| InvalidInput") {
		t.Errorf("another header is missing:\n%s", other)
	}
}

// An app on an older origo has no error fields, files or null in its manifest, so its
// client would have wrong types.
func TestGenerateOldManifest(t *testing.T) {
	_, m := build(t, todos.Routes)
	m.Revision, m.Origo = 0, "v0.4.0"
	src, err := tsclient.Generate(m)
	if src != nil || err == nil || !strings.Contains(err.Error(), "origo v0.4.0") || !strings.Contains(err.Error(), "go get github.com/go-origo/origo@latest") {
		t.Fatalf("%v\n%s", err, src)
	}
}

// bunEnv enables the tests that need Bun and, the first time, the npm registry.
const bunEnv = "ORIGO_TEST_BUN"

func bun(t *testing.T, name string, args ...string) {
	t.Helper()
	out, err := exec.CommandContext(t.Context(), name, args...).CombinedOutput()
	if err != nil {
		t.Fatalf("%s %s: %v\n%s", name, strings.Join(args, " "), err, out)
	}
}

// TestTypeScript type-checks the golden files with the code that uses them, then
// runs that code with Bun against the real apps.
func TestTypeScript(t *testing.T) {
	if os.Getenv(bunEnv) != "1" {
		t.Skip("set " + bunEnv + "=1 to check the generated TypeScript with Bun")
	}
	args := []string{"-p", "typescript@7.1.2", "tsc", "--ignoreConfig", "--noEmit", "--strict", "--noUnusedLocals", "--noUnusedParameters",
		"--noUncheckedIndexedAccess", "--exactOptionalPropertyTypes", "--isolatedDeclarations", "--declaration", "--erasableSyntaxOnly", "--verbatimModuleSyntax",
		"--moduleResolution", "bundler", "--module", "esnext", "--target", "es2022", "--lib", "es2022,dom", "--types", ""}
	for name := range apps {
		args = append(args, filepath.Join("testdata", name+".ts"), filepath.Join("testdata", name+".use.ts"))
	}
	dir := t.TempDir()
	for i, s := range hostile {
		src, err := tsclient.Generate(named(s, s))
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(dir, fmt.Sprintf("hostile%d.ts", i))
		if err := os.WriteFile(path, src, 0o600); err != nil {
			t.Fatal(err)
		}
		args = append(args, path)
	}
	bun(t, "bunx", args...)
	for name, routes := range apps {
		t.Run(name, func(t *testing.T) {
			app, _ := build(t, routes)
			h, err := web.Handler(app)
			if err != nil {
				t.Fatal(err)
			}
			mux := http.NewServeMux()
			mux.Handle("/", h)
			mux.HandleFunc("/proxy/", func(w http.ResponseWriter, _ *http.Request) {
				http.Error(w, "<h1>Bad Gateway</h1>", http.StatusBadGateway)
			})
			mux.HandleFunc("/cut/", func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = w.Write([]byte("event: item\ndata: {\"n\":0}\n\n: ping\n\nevent: it"))
			})
			srv := httptest.NewServer(mux)
			defer srv.Close()
			bun(t, "bun", "run", filepath.Join("testdata", name+".use.ts"), srv.URL)
		})
	}
}
