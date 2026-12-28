package authe2e_test

import (
	"net/http"
	"testing"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/auth"
	"github.com/go-origo/origo/session"
	origotest "github.com/go-origo/origo/testing"
	"github.com/go-origo/origo/web"

	"github.com/go-origo/origo/auth/internal/authe2e/app"
	"github.com/go-origo/origo/auth/internal/authe2e/posts"
	"github.com/go-origo/origo/auth/internal/authe2e/users"
)

func underAPI(a *app.App) {
	a.Public().HTTP("POST /api/login").Command(users.Login)
	a.HTTP("GET /api/me").Command(users.Me)
	a.HTTP("POST /api/posts").Command(posts.Create)
}

// from is a request that a script of origin sends with credentials: "include".
func from(origin, site string) []origotest.RequestOption {
	return []origotest.RequestOption{origotest.Header("Origin", origin), origotest.Header("Sec-Fetch-Site", site)}
}

func wantCORS(t *testing.T, r *origotest.Result, origin, credentials string) {
	t.Helper()
	if o, c := r.Headers.Get("Access-Control-Allow-Origin"), r.Headers.Get("Access-Control-Allow-Credentials"); o != origin || c != credentials {
		t.Errorf("allowed origin = %q, credentials = %q, want %q and %q", o, c, origin, credentials)
	}
}

// By default every origin may call /api/, but a script there can't use the session, even
// where SameSite=Lax lets the cookie through: on another subdomain of the same site.
func TestForeignOriginCannotUseTheSession(t *testing.T) {
	const evil = "https://evil.example.com"
	e := start(t, setup{configure: sessionOnly, routes: underAPI})
	b := e.browser().login(true)
	b.send("GET /api/me").OK().JSON("name", "Ana")

	// The read reaches the server, but a browser hides a response to credentials that
	// does not name the origin and allow them.
	wantCORS(t, b.send("GET /api/me", from(evil, "same-site")...).OK(), "*", "")
	// The write is refused, both when the browser asks first and when it need not.
	asked := append(from(evil, "same-site"), origotest.Header("Access-Control-Request-Method", "POST"), origotest.Header("Access-Control-Request-Headers", "content-type"))
	wantCORS(t, b.send("OPTIONS /api/posts", asked...).Status(204), "*", "")
	wantCORS(t, b.send("POST /api/posts", append(from(evil, "same-site"), origotest.JSON(map[string]string{"title": "x"}))...).Status(403), "*", "")
	// Nor can it log its visitor in to an account of its own. That is no failure of the app,
	// which any site could fill the error reports with.
	r := e.HTTP("POST /api/login", append(from(evil, "cross-site"), origotest.JSON(users.LoginInput{Email: "bob@example.com", Password: password}))...)
	r.Status(http.StatusForbidden).Code("forbidden")
	if c := r.Headers.Values("Set-Cookie"); len(c) > 0 {
		t.Errorf("login from another origin: cookies %q", c)
	}
}

// What a frontend on another origin needs to use the session, and no other gets.
func TestTrustedOriginUsesTheSession(t *testing.T) {
	const spa, evil = "https://app.example.com", "https://evil.example.com"
	e := start(t, setup{routes: underAPI, configure: func(cfg *origo.Config, c *auth.Config) {
		c.Guard = nil
		cfg.HTTP.CORS = web.CORSConfig{AllowedOrigins: []string{spa}, AllowCredentials: true}
		trusted := http.NewCrossOriginProtection()
		if err := trusted.AddTrustedOrigin(spa); err != nil {
			t.Fatal(err)
		}
		origo.Section[session.Config](cfg).CrossOrigin = trusted
	}})
	b := e.browser()
	wantCORS(t, b.send("POST /api/login", append(from(spa, "same-site"), origotest.JSON(users.LoginInput{Email: "ana@example.com", Password: password}))...).OK(), spa, "true")
	wantCORS(t, b.send("GET /api/me", from(spa, "same-site")...).OK().JSON("name", "Ana"), spa, "true")
	post := origotest.JSON(map[string]string{"title": "x"})
	wantCORS(t, b.send("POST /api/posts", append(from(spa, "same-site"), post)...).OK(), spa, "true")

	wantCORS(t, b.send("GET /api/me", from(evil, "same-site")...), "", "")
	wantCORS(t, b.send("POST /api/posts", append(from(evil, "same-site"), post)...).Status(403), "", "")
}
