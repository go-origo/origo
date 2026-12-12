package web

import (
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/go-origo/origo/core"

	"github.com/go-origo/origo/internal/boot"
	"github.com/go-origo/origo/internal/channel"
)

type mockMount struct {
	path string
	h    http.Handler
}

func (*mockMount) Name() string                                   { return "mcp" }
func (*mockMount) Attach(channel.Key, *core.Built) error          { return nil }
func (m *mockMount) MountHTTP(channel.Key) (string, http.Handler) { return m.path, m.h }

func TestMount(t *testing.T) {
	var methods []string
	m := &mockMount{"/mcp", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		methods = append(methods, r.Method)
		_, _ = io.WriteString(w, "mounted")
	})}
	app, _ := build(t, Config{}, func(app *API) { app.HTTP("GET /ping").Command(ok) }, m)
	h := handler(t, app)
	for _, method := range []string{"POST", "GET", "DELETE"} {
		if rec := do(h, method, "/mcp", ""); rec.Code != 200 || rec.Body.String() != "mounted" {
			t.Errorf("%s /mcp: %d %q", method, rec.Code, rec.Body)
		}
	}
	if !slices.Equal(methods, []string{"POST", "GET", "DELETE"}) {
		t.Errorf("methods = %v", methods)
	}
	wantStatus(t, do(h, "GET", "/ping", ""), 200)
}

func TestMountRejections(t *testing.T) {
	h := http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})
	for _, tc := range []struct {
		name  string
		mount *mockMount
		want  string
	}{
		{"command clash", &mockMount{"/ping", h}, "already used"},
		{"no slash", &mockMount{"mcp", h}, "must start with /"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			app := boot.New(API{}, New(Config{}), tc.mount)
			app.HTTP("GET /ping").Command(ok)
			if err := app.Build(); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("Build() = %v, want %q", err, tc.want)
			}
		})
	}
	srv := New(Config{})
	app := boot.New(API{}, srv)
	app.HTTP("GET /ping").Command(ok)
	if err := app.Build(); err != nil {
		t.Fatal(err)
	}
	err := srv.Mount(channel.Key{}, []channel.HTTPMounter{&mockMount{"/x", h}, &mockMount{"", h}, &mockMount{"/y", nil}, &mockMount{"/x", h}})
	if err == nil || !strings.Contains(err.Error(), `"/x" is already used`) {
		t.Errorf("Mount() = %v, want a duplicate", err)
	}
}
