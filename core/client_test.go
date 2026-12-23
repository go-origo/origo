package core_test

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"

	"github.com/go-origo/origo/cli"
	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/boot"
	"github.com/go-origo/origo/internal/channel"
	"github.com/go-origo/origo/mcp"
	"github.com/go-origo/origo/web"
	"github.com/go-origo/origo/web/middleware"
	"github.com/go-origo/origo/ws"
)

func TestClientAddr(t *testing.T) {
	var cliOut bytes.Buffer
	app := boot.New(integrationApp{},
		web.New(web.Config{Middleware: []func(http.Handler) http.Handler{
			middleware.RealIP(netip.MustParsePrefix("127.0.0.0/8")),
			// The WebSocket client sends no X-Forwarded-For.
			func(next http.Handler) http.Handler {
				return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path == "/ws" {
						r.RemoteAddr = "2001:db8::1"
					}
					next.ServeHTTP(w, r)
				})
			},
		}}),
		cli.New(cli.Config{Out: &cliOut}), mcp.New(mcp.Config{Path: "/mcp"}), ws.New(ws.Config{Path: "/ws"}))

	who := func(ctx context.Context) string {
		return core.ClientAddr(ctx).String() + " " + core.ClientNetwork(ctx).String()
	}
	inner := app.Command(func(ctx context.Context, _ core.NoInput) (string, core.NoErrors) { return who(ctx), nil })
	cmd := app.HTTP("GET /who").CLI("who").MCP("who").WS("who").
		Command(func(ctx context.Context, _ core.NoInput) (string, core.NoErrors) {
			nested, err := inner.Call(ctx, core.NoInput{})
			if err != nil || nested != who(ctx) {
				t.Errorf("nested Call = %q %v, want %q", nested, err, who(ctx))
			}
			return who(ctx), nil
		})
	app.HTTP("GET /raw").Handler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, who(r.Context()))
	}))
	h, err := web.Handler(app)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(h)
	defer srv.Close()

	const want = "2001:db8::1 2001:db8::/64"
	send := func(method, path, body string) string {
		t.Helper()
		req, _ := http.NewRequest(method, srv.URL+path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Forwarded-For", "2001:db8::1")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return string(b)
	}
	call := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"who","arguments":{}}}`
	for name, got := range map[string]string{
		"HTTP":      send("GET", "/who", ""),
		"raw":       send("GET", "/raw", ""),
		"MCP":       send("POST", "/mcp", call),
		"MCP batch": send("POST", "/mcp", "["+call+"]"),
		"WS":        string(dialWS(t, srv.Listener.Addr().String(), "/ws", "").call(t, `{"id":1,"method":"who"}`)),
	} {
		if !strings.Contains(got, want) {
			t.Errorf("%s = %s, want %q", name, got, want)
		}
	}

	const none = "invalid IP invalid Prefix"
	if err := app.Exec(t.Context(), "who"); err != nil || !strings.Contains(cliOut.String(), none) {
		t.Errorf("CLI = %q %v, want %q", cliOut.String(), err, none)
	}
	if got, err := cmd.Call(t.Context(), core.NoInput{}); err != nil || got != none {
		t.Errorf("Call = %q %v, want %q", got, err, none)
	}
}

func TestClientNetwork(t *testing.T) {
	for remote, want := range map[string][2]string{
		"192.0.2.1:80":          {"192.0.2.1", "192.0.2.1/32"},
		"[::ffff:192.0.2.1]:80": {"192.0.2.1", "192.0.2.1/32"},
		"[fe80::1%eth0]:80":     {"fe80::1", "fe80::/64"},
		"@":                     {"invalid IP", "invalid Prefix"},
		"":                      {"invalid IP", "invalid Prefix"},
	} {
		ctx := context.WithValue(t.Context(), channel.RemoteAddrKey{}, remote)
		if got := [2]string{core.ClientAddr(ctx).String(), core.ClientNetwork(ctx).String()}; got != want {
			t.Errorf("%q = %q, want %q", remote, got, want)
		}
	}
}
