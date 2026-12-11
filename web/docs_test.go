package web

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/channel"
	"github.com/go-origo/origo/openapi"
)

func TestDocsDisabledByDefault(t *testing.T) {
	h := handler(t, fullApp(t, Config{}))
	wantStatus(t, do(h, http.MethodGet, "/docs", ""), http.StatusNotFound)
}

func TestDocsDefaultSwaggerUI(t *testing.T) {
	app, _ := build(t, Config{Docs: &DocsConfig{}}, func(app *API) {
		app.HTTP("GET /ping").Command(ok)
	})
	h := handler(t, app)

	rec := do(h, http.MethodGet, "/docs", "")
	wantStatus(t, rec, http.StatusOK)
	if ct := rec.Header().Get("Content-Type"); ct != "text/html; charset=utf-8" {
		t.Fatalf("Content-Type = %q, want text/html; charset=utf-8", ct)
	}
	body := rec.Body.String()
	for _, want := range []string{
		"<title>API Documentation</title>",
		defaultSwaggerBundleURL,
		defaultSwaggerCSSURL,
		`integrity="` + defaultSwaggerBundleIntegrity + `" crossorigin="anonymous"`,
		`integrity="` + defaultSwaggerCSSIntegrity + `" crossorigin="anonymous"`,
		`url: "/openapi.json"`,
		`<div id="swagger-ui"></div>`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("GET /docs body missing %q\nbody:\n%s", want, body)
		}
	}

	headRec := do(h, http.MethodHead, "/docs", "")
	wantStatus(t, headRec, http.StatusOK)
	if ct := headRec.Header().Get("Content-Type"); ct != "text/html; charset=utf-8" {
		t.Fatalf("HEAD Content-Type = %q", ct)
	}
	if headRec.Body.Len() != 0 {
		t.Fatalf("HEAD body len = %d, want 0", headRec.Body.Len())
	}

	wantStatus(t, do(h, http.MethodPost, "/docs", ""), http.StatusMethodNotAllowed)

	titledApp, _ := build(t, Config{Title: "Todos API", Docs: &DocsConfig{}}, func(app *API) {
		app.HTTP("GET /ping").Command(ok)
	})
	titledRec := do(handler(t, titledApp), http.MethodGet, "/docs", "")
	wantStatus(t, titledRec, http.StatusOK)
	if !strings.Contains(titledRec.Body.String(), "<title>Todos API</title>") {
		t.Errorf("titled body missing Todos API:\n%s", titledRec.Body.String())
	}
}

func TestDocsSwaggerUIEscaping(t *testing.T) {
	app, _ := build(t, Config{
		Title:       `Evil "API" <script>alert(1)</script>`,
		OpenAPIPath: `/spec"</script><script>alert(1).json`,
		Docs:        &DocsConfig{},
	}, func(app *API) {
		app.HTTP("GET /ping").Command(ok)
	})
	rec := do(handler(t, app), http.MethodGet, "/docs", "")
	wantStatus(t, rec, http.StatusOK)
	body := rec.Body.String()

	for _, forbidden := range []string{
		"<script>alert(1)</script>",
		"</script><script>alert(1)",
		`Evil "API"`,
	} {
		if strings.Contains(body, forbidden) {
			t.Fatalf("unescaped payload %q leaked into HTML:\n%s", forbidden, body)
		}
	}
	if !strings.Contains(body, "<title>Evil &#34;API&#34; &lt;script&gt;alert(1)&lt;/script&gt;</title>") {
		t.Errorf("title was not HTML-escaped as expected:\n%s", body)
	}
	if !strings.Contains(body, `\u003c/script\u003e`) && !strings.Contains(body, `\x3c/script\x3e`) {
		t.Errorf("SpecURL was not JS-escaped in script block:\n%s", body)
	}

	// Verify line/paragraph separators, ampersands, and attribute injection are escaped too.
	rec2 := httptest.NewRecorder()
	SwaggerUI(SwaggerConfig{
		BundleURL:       `/js"onerror="x.js`,
		CSSURL:          `/css"><style>x</style>`,
		BundleIntegrity: `sha384-a"b`,
		CSSIntegrity:    `sha384-c<d`,
	})(DocsInfo{
		Title: "T",
		Spec:  []byte("{\"x\":\"a&b<c>d\u2028\u2029\\\\\"\"}"),
	}).ServeHTTP(rec2, httptest.NewRequest(http.MethodGet, "/docs", nil))
	wantStatus(t, rec2, http.StatusOK)
	body2 := rec2.Body.String()
	for _, forbidden := range []string{
		"\u2028",
		"\u2029",
		`<style>x</style>`,
		`"onerror="`,
		`sha384-a"b`,
		`sha384-c<d`,
	} {
		if strings.Contains(body2, forbidden) {
			t.Fatalf("unescaped payload %q leaked into HTML:\n%s", forbidden, body2)
		}
	}
	for _, want := range []string{`\u0026`, `\u003c`, `\u003e`, `\u2028`, `\u2029`} {
		if !strings.Contains(body2, want) {
			t.Errorf("expected %q in JS-escaped spec:\n%s", want, body2)
		}
	}
}

func TestDocsCustomSwaggerConfigAndPaths(t *testing.T) {
	app, _ := build(t, Config{
		Title:       "Ignored Title",
		OpenAPIPath: "/spec/api.json",
		Docs: &DocsConfig{
			Path: "/swagger",
			Renderer: SwaggerUI(SwaggerConfig{
				BundleURL: "/assets/swagger-ui-bundle.js",
				CSSURL:    "/assets/swagger-ui.css",
				Title:     "Custom Console",
			}),
		},
	}, func(app *API) {
		app.HTTP("GET /ping").Command(ok)
	})
	h := handler(t, app)

	wantStatus(t, do(h, http.MethodGet, "/docs", ""), http.StatusNotFound)

	rec := do(h, http.MethodGet, "/swagger", "")
	wantStatus(t, rec, http.StatusOK)
	body := rec.Body.String()
	for _, want := range []string{
		"<title>Custom Console</title>",
		`href="/assets/swagger-ui.css"`,
		`src="/assets/swagger-ui-bundle.js"`,
		`url: "/spec/api.json"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("body missing %q\nbody:\n%s", want, body)
		}
	}
	if strings.Contains(body, "unpkg.com") || strings.Contains(body, "Ignored Title") {
		t.Errorf("unexpected default asset or overridden title in body:\n%s", body)
	}

	slashApp, _ := build(t, Config{
		Docs: &DocsConfig{Path: "/docs/"},
	}, func(app *API) {
		app.HTTP("GET /ping").Command(ok)
	})
	slashH := handler(t, slashApp)
	wantStatus(t, do(slashH, http.MethodGet, "/docs/", ""), http.StatusOK)
	wantStatus(t, do(slashH, http.MethodGet, "/docs/extra", ""), http.StatusNotFound)

	exactWithSubrouteApp, _ := build(t, Config{
		Docs: &DocsConfig{Path: "/docs/"},
	}, func(app *API) {
		app.HTTP("GET /docs/{x}").Command(func(_ context.Context, in pathX) (string, core.NoErrors) {
			return in.X, nil
		})
	})
	subH := handler(t, exactWithSubrouteApp)
	subRec := do(subH, http.MethodGet, "/docs/", "")
	wantStatus(t, subRec, http.StatusOK)
	if !strings.Contains(subRec.Body.String(), "SwaggerUIBundle") {
		t.Errorf("GET /docs/ did not serve docs UI")
	}
	wantStatus(t, do(subH, http.MethodGet, "/docs/item-1", ""), http.StatusOK)
}

func TestDocsCustomRendererParserAndMiddleware(t *testing.T) {
	var seen DocsInfo
	mw := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("X-Docs-MW", "wrapped")
			next.ServeHTTP(w, r)
		})
	}
	customRenderer := func(info DocsInfo) http.Handler {
		seen = info
		var doc openapi.Document
		if err := json.Unmarshal(info.Spec, &doc); err != nil {
			return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				http.Error(w, err.Error(), http.StatusInternalServerError)
			})
		}
		summary := fmt.Sprintf("title=%s specURL=%s paths=%d hasPing=%v",
			info.Title, info.SpecURL, len(doc.Paths), doc.Paths["/ping"]["get"] != nil)
		return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			_, _ = w.Write([]byte(summary))
		})
	}

	app, _ := build(t, Config{
		Title:       "Custom Parser",
		OpenAPIPath: "-",
		Docs:        &DocsConfig{Renderer: customRenderer},
		Middleware:  []func(http.Handler) http.Handler{mw},
	}, func(app *API) {
		app.HTTP("GET /ping").Command(ok)
	})
	h := handler(t, app)

	wantStatus(t, do(h, http.MethodGet, "/openapi.json", ""), http.StatusNotFound)
	rec := do(h, http.MethodGet, "/docs", "")
	wantStatus(t, rec, http.StatusOK)
	if rec.Header().Get("X-Docs-MW") != "wrapped" {
		t.Errorf("X-Docs-MW = %q, want wrapped", rec.Header().Get("X-Docs-MW"))
	}
	if seen.SpecURL != "" || len(seen.Spec) == 0 {
		t.Fatalf("seen = {Title:%q SpecURL:%q len(Spec):%d}", seen.Title, seen.SpecURL, len(seen.Spec))
	}
	want := "title=Custom Parser specURL= paths=1 hasPing=true"
	if rec.Body.String() != want {
		t.Fatalf("body = %q, want %q", rec.Body.String(), want)
	}
}

func TestDocsDirectSwaggerUICall(t *testing.T) {
	emptyRec := httptest.NewRecorder()
	SwaggerUI()(DocsInfo{}).ServeHTTP(emptyRec, httptest.NewRequest(http.MethodGet, "/docs", nil))
	wantStatus(t, emptyRec, http.StatusOK)
	if !strings.Contains(emptyRec.Body.String(), "<title>API Documentation</title>") {
		t.Errorf("empty DocsInfo body:\n%s", emptyRec.Body.String())
	}

	inlineSpec := []byte(`{"openapi":"3.1.0","info":{"title":"</script><script>alert(1)"}}`)
	inlineRec := httptest.NewRecorder()
	SwaggerUI()(DocsInfo{Title: "Inline", Spec: inlineSpec}).ServeHTTP(inlineRec, httptest.NewRequest(http.MethodGet, "/docs", nil))
	wantStatus(t, inlineRec, http.StatusOK)
	body := inlineRec.Body.String()
	if strings.Contains(body, "</script><script>alert(1)") {
		t.Fatalf("unescaped script in inline spec:\n%s", body)
	}
	if !strings.Contains(body, "spec: JSON.parse(") {
		t.Errorf("expected inline spec JSON.parse in body:\n%s", body)
	}

	app, _ := build(t, Config{
		OpenAPIPath: "-",
		Docs:        &DocsConfig{Renderer: SwaggerUI(SwaggerConfig{Title: "Inline UI"})},
	}, func(app *API) {
		app.HTTP("GET /ping").Command(ok)
	})
	rec := do(handler(t, app), http.MethodGet, "/docs", "")
	wantStatus(t, rec, http.StatusOK)
	if !strings.Contains(rec.Body.String(), "<title>Inline UI</title>") || !strings.Contains(rec.Body.String(), "spec: JSON.parse(") {
		t.Errorf("explicit SwaggerUI with OpenAPIPath \"-\" failed:\n%s", rec.Body.String())
	}
}

func TestDocsSpecIsolation(t *testing.T) {
	app, _ := build(t, Config{
		Docs: &DocsConfig{
			Renderer: func(info DocsInfo) http.Handler {
				clear(info.Spec)
				return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					w.WriteHeader(http.StatusOK)
				})
			},
		},
	}, func(app *API) {
		app.HTTP("GET /ping").Command(ok)
	})

	spec, err := Spec(app)
	if err != nil {
		t.Fatal(err)
	}
	var doc openapi.Document
	if err := json.Unmarshal(spec, &doc); err != nil {
		t.Fatalf("Spec(app) corrupted after renderer mutated info.Spec: %v", err)
	}
	rec := do(handler(t, app), http.MethodGet, "/openapi.json", "")
	wantStatus(t, rec, http.StatusOK)
	if rec.Body.String() != string(spec) {
		t.Fatalf("/openapi.json differs from Spec(app)")
	}
}

func TestDocsBuildErrors(t *testing.T) {
	dummyMount := &mockMount{"/docs", http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})}

	for _, tc := range []struct {
		name  string
		cfg   Config
		setup func(*API)
		extra []core.Channel
		want  string
	}{
		{
			name:  "missing leading slash",
			cfg:   Config{Docs: &DocsConfig{Path: "docs"}},
			setup: func(app *API) { app.HTTP("GET /ping").Command(ok) },
			want:  "must start with /",
		},
		{
			name:  "command GET collision",
			cfg:   Config{Docs: &DocsConfig{Path: "/docs"}},
			setup: func(app *API) { app.HTTP("GET /docs").Command(ok) },
			want:  "already used",
		},
		{
			name:  "command POST collision",
			cfg:   Config{Docs: &DocsConfig{Path: "/docs"}},
			setup: func(app *API) { app.HTTP("POST /docs").Command(ok) },
			want:  "already used",
		},
		{
			name:  "openapi path collision at /docs",
			cfg:   Config{OpenAPIPath: "/docs", Docs: &DocsConfig{}},
			setup: func(app *API) { app.HTTP("GET /ping").Command(ok) },
			want:  "already used",
		},
		{
			name:  "openapi path collision at /openapi.json",
			cfg:   Config{Docs: &DocsConfig{Path: "/openapi.json"}},
			setup: func(app *API) { app.HTTP("GET /ping").Command(ok) },
			want:  "already used",
		},
		{
			name:  "mounted channel collision",
			cfg:   Config{Docs: &DocsConfig{Path: "/docs"}},
			setup: func(app *API) { app.HTTP("GET /ping").Command(ok) },
			extra: []core.Channel{dummyMount},
			want:  "already used",
		},
		{
			name: "mux wildcard collision",
			cfg:  Config{Docs: &DocsConfig{Path: "/items/{other}"}},
			setup: func(app *API) {
				app.HTTP("GET /items/{x}").Command(func(context.Context, pathX) (string, core.NoErrors) { return "", nil })
			},
			want: "GET /items/{other}",
		},
		{
			name:  `default swagger with OpenAPIPath "-"`,
			cfg:   Config{OpenAPIPath: "-", Docs: &DocsConfig{}},
			setup: func(app *API) { app.HTTP("GET /ping").Command(ok) },
			want:  "requires an active OpenAPI route",
		},
		{
			name:  "default swagger with OpenAPIPath dash",
			cfg:   Config{OpenAPIPath: "-", Docs: &DocsConfig{}},
			setup: func(app *API) { app.HTTP("GET /ping").Command(ok) },
			want:  "requires an active OpenAPI route",
		},
		{
			name:  "nil handler from renderer",
			cfg:   Config{Docs: &DocsConfig{Renderer: func(DocsInfo) http.Handler { return nil }}},
			setup: func(app *API) { app.HTTP("GET /ping").Command(ok) },
			want:  "nil handler",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			app := core.New(channel.Key{}, API{}, append([]core.Channel{New(tc.cfg)}, tc.extra...)...)
			tc.setup(app)
			err := app.Build()
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Build() = %v, want substring %q", err, tc.want)
			}
		})
	}
}
