package origotest_test

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/cli"
	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/mcp"
	origotest "github.com/go-origo/origo/testing"
	"github.com/go-origo/origo/web"
)

type OpenInput struct {
	ID string `json:"id"`
}

func OpenInvoice(ctx context.Context, in OpenInput) (core.Redirect, core.NoErrors) {
	link, err := origo.FrontendURL(ctx, "/invoices/"+url.PathEscape(in.ID))
	return core.Redirect{URL: link}, err
}

type loginOutput struct {
	core.Redirect
	Cookie http.Cookie `http:"header=Set-Cookie"`
}

func login(ctx context.Context, _ core.NoInput) (loginOutput, core.NoErrors) {
	link, err := origo.FrontendURL(ctx, "/home")
	return loginOutput{
		Redirect: core.Redirect{URL: link, Status: http.StatusSeeOther},
		Cookie:   http.Cookie{Name: "session", Value: "s1", HttpOnly: true, Secure: true, SameSite: http.SameSiteLaxMode},
	}, err
}

type gotoInput struct {
	URL    string `json:"url"`
	Status int    `json:"status"`
}

func goTo(_ context.Context, in gotoInput) (core.Redirect, core.NoErrors) {
	return core.Redirect{URL: in.URL, Status: in.Status}, nil
}

func TestRedirect(t *testing.T) {
	const invoice = "https://app.example.com/invoices/42"
	var open *core.Command[OpenInput, core.Redirect]
	var enter *core.Command[core.NoInput, loginOutput]
	c := origotest.New(t, origo.Options[core.App]{
		Config: origo.Config{Channels: []core.Channel{web.New(web.Config{OpenAPIPath: "/openapi.json"}), cli.New(cli.Config{}), mcp.New(mcp.Config{})}},
		Env: origo.NewEnv(map[string]string{
			"APP_URL":          "https://api.example.com",
			"APP_FRONTEND_URL": "https://app.example.com",
		}),
		Register: func(a *core.App) {
			open = a.HTTP("GET /i/{id}").CLI("open").MCP("open").Command(OpenInvoice)
			enter = a.HTTP("POST /login").CLI("login").MCP("login").Command(login)
			a.HTTP("GET /goto").CLI("goto").MCP("goto").Command(goTo)
		},
	})

	r := c.HTTP("GET /i/42").Status(302).
		Header("Location", "https://app.example.com/invoices/42")
	if len(r.Body) != 0 || r.Headers.Get("Content-Type") != "" {
		t.Errorf("HTTP body = %q, Content-Type %q, want none", r.Body, r.Headers.Get("Content-Type"))
	}
	c.CLI("open", "--id=42").OK().JSONEq(`"` + invoice + `"`)
	c.MCP("open", OpenInput{ID: "42"}).OK().JSONEq(`"` + invoice + `"`)
	origotest.Parity(t, c, open, OpenInput{ID: "42"})

	for id, segment := range map[string]string{"100%": "100%25", "../../logout": "..%2F..%2Flogout", "a?admin=1#x": "a%3Fadmin=1%23x", "\n": "%0A"} {
		c.HTTP("GET /i/"+url.PathEscape(id)).Status(302).Header("Location", "https://app.example.com/invoices/"+segment)
		c.CLI("open", "--id="+id).OK().JSONEq(`"https://app.example.com/invoices/` + segment + `"`)
	}

	c.HTTP("POST /login").Status(303).Header("Location", "https://app.example.com/home").
		Header("Set-Cookie", "session=s1; HttpOnly; Secure; SameSite=Lax")
	origotest.Parity(t, c, enter, core.NoInput{})

	refused := gotoInput{URL: "javascript:alert(1)"}
	r = c.HTTP("GET /goto", origotest.Query("url", refused.URL)).Status(500).Category(core.CategoryInternal)
	if r.Headers.Get("Location") != "" {
		t.Errorf("a refused URL was sent: %v", r.Headers)
	}
	c.CLI("goto", "--url="+refused.URL).Category(core.CategoryInternal)
	c.MCP("goto", refused).Category(core.CategoryInternal)
	c.HTTP("GET /goto", origotest.Query("url", "https://example.com"), origotest.Query("status", "307")).Status(500)

	var doc struct {
		Paths map[string]map[string]struct {
			Responses map[string]struct {
				Description string         `json:"description"`
				Headers     map[string]any `json:"headers"`
				Content     map[string]any `json:"content"`
			} `json:"responses"`
		} `json:"paths"`
	}
	c.HTTP("GET /openapi.json").OK().Decode(&doc)
	responses := doc.Paths["/i/{id}"]["get"].Responses
	for status, text := range map[string]string{"302": "Found", "303": "See Other"} {
		got, ok := responses[status]
		if !ok || got.Description != text || got.Headers["Location"] == nil || got.Content != nil {
			t.Errorf("OpenAPI %s = %+v", status, got)
		}
	}
	for status := range responses {
		if strings.HasPrefix(status, "2") {
			t.Errorf("OpenAPI documents a %s for a redirect", status)
		}
	}
}
