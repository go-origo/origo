package web

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"strings"
	"sync"
	"testing"

	"github.com/go-origo/origo/core"

	"github.com/go-origo/origo/internal/boot"
	"github.com/go-origo/origo/openapi"
)

func specOf(t *testing.T, app *API) map[string]any {
	t.Helper()
	b, err := Spec(app)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func at(t *testing.T, m any, path ...string) any {
	t.Helper()
	for _, p := range path {
		next, ok := m.(map[string]any)[p]
		if !ok {
			t.Fatalf("no %q in path %v", p, path)
		}
		m = next
	}
	return m
}

func TestOpenAPI(t *testing.T) {
	app, _ := build(t, Config{Title: "T", Version: "1.2", Description: "D"}, func(app *API) {
		app.OnOpenAPI(func(doc *openapi.Document) {
			doc.Components.SecuritySchemes = map[string]openapi.SecurityScheme{"bearer": {Type: "http", Scheme: "bearer"}}
			for _, ops := range doc.Paths {
				for _, op := range ops {
					op.Security = []map[string][]string{{"bearer": {}}}
				}
			}
			doc.Paths["/ping"]["get"].Security = []map[string][]string{} // public
		})
		app.HTTP("POST /items/{id}").Command(createItem)
		app.HTTP("GET /raw/bytes").Command(func(context.Context, core.NoInput) (rawOut, core.NoErrors) { return rawOut{}, nil })
		app.HTTP("GET /fail").Command(fail)
		app.HTTP("GET /gone").Command(gone)
		app.HTTP("GET /ping").Command(ok)
		app.HTTP("GET /cookies").Command(func(context.Context, core.NoInput) (cookieOut, core.NoErrors) { return cookieOut{}, nil })
	})
	spec := specOf(t, app)
	if spec["openapi"] != "3.1.0" || at(t, spec, "info", "title") != "T" || at(t, spec, "info", "version") != "1.2" || at(t, spec, "info", "description") != "D" {
		t.Errorf("header = %v", spec)
	}
	post := at(t, spec, "paths", "/items/{id}", "post").(map[string]any)
	params := map[string]string{}
	for _, p := range post["parameters"].([]any) {
		p := p.(map[string]any)
		params[p["name"].(string)] = p["in"].(string)
	}
	if want := map[string]string{"id": "path", "limit": "query", "wait": "query", "X-Trace": "header", "sid": "cookie"}; len(params) != len(want) {
		t.Errorf("params = %v", params)
	} else {
		for k, v := range want {
			if params[k] != v {
				t.Errorf("param %s in %q, want %q", k, params[k], v)
			}
		}
	}
	if at(t, post, "requestBody", "required") != true {
		t.Errorf("request body is not required")
	}
	responses := post["responses"].(map[string]any)
	for _, status := range []string{"200", "201", "400", "413", "415", "500"} {
		if responses[status] == nil {
			t.Errorf("no %s response in %v", status, responses)
		}
	}
	at(t, post, "responses", "201", "headers", "Location")
	at(t, spec, "paths", "/items/{id}", "post", "responses", "201", "content", "application/json")

	at(t, spec, "paths", "/raw/bytes", "get", "responses", "200", "content", "image/png")
	cookieHeaders := at(t, spec, "paths", "/cookies", "get", "responses", "204", "headers", "Set-Cookie", "schema", "type")
	if cookieHeaders != "array" {
		t.Errorf("Set-Cookie schema = %v", cookieHeaders)
	}

	oneOf := at(t, spec, "paths", "/gone", "get", "responses", "404", "content", "application/problem+json", "schema", "oneOf")
	if len(oneOf.([]any)) != 2 {
		t.Errorf("oneOf = %v", oneOf)
	}
	at(t, spec, "paths", "/fail", "get", "responses", "429", "headers", "Retry-After")
	at(t, spec, "paths", "/fail", "get", "responses", "402")

	if sec := at(t, spec, "paths", "/items/{id}", "post", "security").([]any); len(sec) != 1 {
		t.Errorf("security = %v", sec)
	}
	if sec := at(t, spec, "paths", "/ping", "get", "security").([]any); len(sec) != 0 {
		t.Errorf("public security = %v", sec)
	}
	at(t, spec, "components", "securitySchemes", "bearer")

	rec := do(handler(t, app), "GET", "/openapi.json", "")
	wantStatus(t, rec, 200)
	if rec.Header().Get("Content-Type") != "application/json" {
		t.Errorf("Content-Type = %q", rec.Header().Get("Content-Type"))
	}
	want, _ := Spec(app)
	if rec.Body.String() != string(want) {
		t.Errorf("route and Spec differ")
	}
}

func TestOpenAPIPaths(t *testing.T) {
	for _, tc := range []struct {
		name   string
		cfg    Config
		route  string
		served bool
	}{
		{"custom", Config{OpenAPIPath: "/docs/api.json"}, "/docs/api.json", true},
		{"default gone", Config{OpenAPIPath: "/docs/api.json"}, "/openapi.json", false},
		{"dash", Config{OpenAPIPath: "-"}, "/openapi.json", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			app, _ := build(t, tc.cfg, func(app *API) { app.HTTP("GET /ping").Command(ok) })
			rec := do(handler(t, app), "GET", tc.route, "")
			if got := rec.Code == 200; got != tc.served {
				t.Errorf("GET %s: status %d, served = %v, want %v", tc.route, rec.Code, got, tc.served)
			}
			if _, err := Spec(app); err != nil {
				t.Error(err)
			}
		})
	}
	srv := New(Config{OpenAPIPath: "/ping"})
	app := boot.New(API{}, srv)
	app.HTTP("GET /ping").Command(ok)
	if err := app.Build(); err == nil || !strings.Contains(err.Error(), "already used") {
		t.Errorf("Build() = %v, want a clash with /ping", err)
	}
}

func TestDefaultOpenAPIInfo(t *testing.T) {
	app, _ := build(t, Config{}, func(app *API) { app.HTTP("GET /ping").Command(ok) })
	spec := specOf(t, app)
	if at(t, spec, "info", "title") != "API" || at(t, spec, "info", "version") != "0.0.0" {
		t.Errorf("info = %v", spec["info"])
	}
}

func TestLazyOpenAPIWhenDisabled(t *testing.T) {
	for _, tc := range []struct {
		name string
		cfg  Config
	}{
		{"OpenAPIPathDash", Config{Title: "Lazy API", OpenAPIPath: "-"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			app, srv := build(t, tc.cfg, func(app *API) {
				app.HTTP("GET /ping").Command(ok)
			})
			if srv.spec != nil {
				t.Fatal("expected OpenAPI spec to be deferred when disabled without Docs")
			}
			if srv.specBuilt == nil {
				t.Fatal("expected deferred specBuilt to be retained until first Spec call")
			}

			// Concurrent Spec(app) calls must be race-free and return identical valid JSON.
			const callers = 16
			results := make([][]byte, callers)
			errs := make([]error, callers)
			var wg sync.WaitGroup
			for i := range callers {
				wg.Go(func() {
					results[i], errs[i] = Spec(app)
				})
			}
			wg.Wait()
			for i := range callers {
				if errs[i] != nil {
					t.Fatalf("caller %d Spec() error = %v", i, errs[i])
				}
				if i > 0 && !bytes.Equal(results[i], results[0]) {
					t.Fatalf("caller %d got differing spec bytes", i)
				}
			}
			var doc openapi.Document
			if err := json.Unmarshal(results[0], &doc); err != nil {
				t.Fatalf("unmarshal lazy spec: %v", err)
			}
			if doc.Info.Title != "Lazy API" || doc.Paths["/ping"]["get"] == nil {
				t.Fatalf("unexpected lazy spec doc: %+v", doc)
			}
			if srv.specBuilt != nil || srv.specEndpoints != nil {
				t.Fatal("expected specBuilt and specEndpoints to be nil after first Spec call")
			}
		})
	}

	// Duplicate OpenAPI paths ({x} vs {x...}) must still fail at Build time even when disabled.
	for _, tc := range []struct {
		name string
		cfg  Config
	}{
		{"OpenAPIPathDash duplicate", Config{OpenAPIPath: "-"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			app := boot.New(API{}, New(tc.cfg))
			app.HTTP("GET /files/{x}").Command(func(_ context.Context, in pathX) (string, core.NoErrors) { return in.X, nil })
			app.HTTP("GET /files/{x...}").Command(func(_ context.Context, in pathX) (string, core.NoErrors) { return in.X, nil })
			err := app.Build()
			if err == nil || !strings.Contains(err.Error(), "GET /files/{x} is also documented at") {
				t.Fatalf("Build() = %v, want duplicate OpenAPI path error", err)
			}
		})
	}

	// When Docs is configured (or OpenAPI is enabled), spec is still built eagerly during Build.
	t.Run("eager_with_docs", func(t *testing.T) {
		_, srv := build(t, Config{
			OpenAPIPath: "-",
			Docs:        &DocsConfig{Renderer: SwaggerUI()},
		}, func(app *API) {
			app.HTTP("GET /ping").Command(ok)
		})
		if srv.spec == nil || srv.specBuilt != nil {
			t.Fatal("expected eager spec build when Docs is configured")
		}
	})
}

func listItems(context.Context, core.NoInput) (string, core.NoErrors) { return "", nil }

func TestOpenAPINamesFromFunctions(t *testing.T) {
	literal := func(context.Context, core.NoInput) (string, core.NoErrors) { return "", nil }
	app, _ := build(t, Config{}, func(app *API) {
		app.HTTP("GET /auto").Command(ok)
		app.HTTP("GET /tags").Doc(core.Doc{Tags: []string{"Shop"}}).Command(fail)
		app.HTTP("GET /id").Doc(core.Doc{OperationID: "goneItem"}).Command(gone)
		app.HTTP("GET /twice").Command(listItems)
		app.HTTP("POST /twice").Command(listItems)
		app.HTTP("GET /taken").Doc(core.Doc{OperationID: "web.createItem"}).Command(literal)
		app.HTTP("POST /items/{id}").Command(createItem)
		app.HTTP("GET /literal").Command(literal)
	})
	paths := at(t, specOf(t, app), "paths")
	for _, c := range []struct{ method, path, tag, id string }{
		{"get", "/auto", "web", "web.ok"},
		{"get", "/tags", "Shop", "web.fail"},
		{"get", "/id", "web", "goneItem"},
		{"get", "/twice", "web", ""},
		{"post", "/twice", "web", ""},
		{"get", "/taken", "", "web.createItem"},
		{"post", "/items/{id}", "web", ""},
		{"get", "/literal", "", ""},
	} {
		op := at(t, paths, c.path, c.method).(map[string]any)
		id, _ := op["operationId"].(string)
		tag := ""
		if tags, _ := op["tags"].([]any); len(tags) == 1 {
			tag, _ = tags[0].(string)
		}
		if tag != c.tag || id != c.id {
			t.Errorf("%s %s: tag %q, operationId %q, want %q, %q", c.method, c.path, tag, id, c.tag, c.id)
		}
	}
}
