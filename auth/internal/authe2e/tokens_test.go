package authe2e_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	googlegrpc "google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/auth"
	"github.com/go-origo/origo/auth/authtest"
	"github.com/go-origo/origo/core"
	db "github.com/go-origo/origo/database"
	"github.com/go-origo/origo/database/model"
	"github.com/go-origo/origo/grpc"
	"github.com/go-origo/origo/session"
	origotest "github.com/go-origo/origo/testing"
	"github.com/go-origo/origo/web"

	"github.com/go-origo/origo/auth/internal/authe2e/apitokens"
	"github.com/go-origo/origo/auth/internal/authe2e/app"
	"github.com/go-origo/origo/auth/internal/authe2e/models"
	"github.com/go-origo/origo/auth/internal/authe2e/tokens"
	"github.com/go-origo/origo/auth/internal/authe2e/users"
)

func tokensOn(_ *origo.Config, c *auth.Config) {
	c.Guard, c.Tokens, c.TokenPrefix = nil, true, "blog_"
}

func tokenRoutes(a *app.App) {
	a.WithAuth().HTTP("POST /confirm-password").Command(confirm)
	secure := a.RequirePassword().Branch()
	secure.HTTP("POST /tokens").Command(tokens.Create)
	secure.HTTP("GET /tokens").Command(tokens.List)
	secure.HTTP("DELETE /tokens/{id}").Command(tokens.Revoke)
	secure.HTTP("DELETE /tokens").Command(tokens.RevokeAll)
	a.Public().HTTP("POST /tokens/device").Command(tokens.Device)
	a.WithAuth().HTTP("DELETE /tokens/current").Command(tokens.RevokeCurrent)

	list := func(ctx context.Context, _ core.NoInput) (name, core.NoErrors) {
		return name{auth.User[models.User](ctx).Name}, nil
	}
	a.RequireScopes("orders:read").HTTP("GET /orders").WS("orders.list").MCP("orders_list").Command(list)
	a.RequireScopes("orders:read").RequireScopes("orders:write").HTTP("GET /both").Command(list)
	a.WithAuth().RequireScopes("orders:read", "orders:write").HTTP("PUT /orders").Command(list)
	a.RequireAnyScope("orders:write", "orders:admin").HTTP("POST /orders").Command(list)
	a.Public().HTTP("GET /who").WS("who").MCP("who").Command(func(ctx context.Context, _ core.NoInput) (name, core.NoErrors) {
		if user := auth.User[models.User](ctx); user != nil {
			return name{user.Name}, nil
		}
		return name{"guest"}, nil
	})
}

func startTokens(t *testing.T, clock *origotest.Clock) *env {
	t.Helper()
	s := setup{configure: tokensOn, routes: tokenRoutes}
	if clock != nil {
		s.options = append(s.options, origotest.WithClock(clock))
	}
	return start(t, s)
}

// The app may write the migration itself, with more columns.
func TestTokensTableOfTheApp(t *testing.T) {
	e := startTokens(t, nil)
	e.db(func(ctx context.Context) error {
		_, err := db.Exec(ctx, "ALTER TABLE personal_access_tokens ADD COLUMN note TEXT")
		return err
	})
	made := e.token(&e.ana)
	e.HTTP("GET /me", bearer(made)).OK()
	b := e.browser().login(false).confirm()
	b.send("GET /tokens").OK().JSON("0.name", "CI")
	b.send(fmt.Sprintf("DELETE /tokens/%d", made.Token.ID)).OK()
}

func (e *env) token(user *models.User, options ...auth.TokenOption) *auth.NewAccessToken {
	e.t.Helper()
	var made *auth.NewAccessToken
	e.db(func(ctx context.Context) (err error) {
		made, err = auth.CreateToken(ctx, user, "CI", options...)
		return err
	})
	return made
}

func bearer(made *auth.NewAccessToken) origotest.RequestOption { return token(made.PlainText()) }

// prune runs auth:prune-tokens and checks what it prints.
func (e *env) prune(want string, args ...string) {
	e.t.Helper()
	r := e.CLI(append([]string{"auth:prune-tokens"}, args...)...).OK()
	if got := strings.TrimSpace(string(r.Body)); got != want {
		e.t.Errorf("auth:prune-tokens printed %q, want %q", got, want)
	}
}

func (c wsConn) expect(t *testing.T, method, want string) {
	t.Helper()
	if got := c.call(t, method, `{}`); !strings.Contains(got, want) {
		t.Fatalf("%s = %s, want %s", method, got, want)
	}
}

// The whole life of a token as a browser and a script see it.
func TestPersonalAccessTokens(t *testing.T) {
	e := startTokens(t, nil)
	b := e.browser().login(false)
	in := map[string]any{"name": "Reports", "scopes": []string{"orders:read"}}
	b.post("POST /tokens", in).Status(423)
	b.confirm()
	b.post("POST /tokens", map[string]any{"name": "Reports", "scopes": []string{"admin"}}).Status(400).Field("scopes", "has a scope that does not exist")
	b.post("POST /tokens", map[string]any{"name": "Reports", "scopes": []string{}}).Status(400).Category(core.CategoryInvalid)
	var made tokens.CreateOutput
	b.post("POST /tokens", in).OK().Decode(&made)
	if !strings.HasPrefix(made.Token, "blog_") {
		t.Error("the token has no prefix")
	}

	e.HTTP("GET /orders", token(made.Token)).OK().JSON("name", "Ana")
	e.HTTP("GET /me", token(made.Token)).OK().JSON("name", "Ana")
	e.HTTP("GET /who", token(made.Token)).OK().JSON("name", "Ana")
	e.HTTP("GET /posts/1", token(made.Token)).OK().JSON("viewer", "1")
	e.HTTP("GET /who").OK().JSON("name", "guest")
	// A token does not manage tokens, and has no session to end.
	for _, target := range []string{"POST /tokens", "GET /tokens", "DELETE /tokens/1", "DELETE /tokens"} {
		e.HTTP(target, token(made.Token), origotest.JSON(in)).Status(423)
		b.send(target, token(made.Token), origotest.JSON(in)).Status(423)
	}
	b.send("POST /logout", token(made.Token)).Status(400).Code("session_required")
	b.send("GET /me").OK()

	var list []auth.PersonalAccessToken
	r := b.send("GET /tokens").OK().Decode(&list)
	if len(list) != 1 || list[0].Name != "Reports" || list[0].LastUsedAt == nil || list[0].ExpiresAt == nil {
		t.Fatalf("tokens = %s", r.Body)
	}
	secret := made.Token[len(made.Token)-48 : len(made.Token)-8]
	if strings.Contains(string(r.Body), secret) || strings.Contains(string(r.Body), "hash") {
		t.Error("the list shows the token")
	}
	e.db(func(ctx context.Context) error {
		var stored []string
		if err := db.Select(ctx, &stored, "SELECT token FROM personal_access_tokens"); err != nil {
			return err
		}
		if len(stored) != 1 || len(stored[0]) != 64 || strings.Contains(made.Token, stored[0]) {
			t.Error("the table does not hold the hash")
		}
		return nil
	})

	// A new password leaves it alone.
	b.post("PUT /password", users.UpdatePasswordInput{CurrentPassword: password, Password: "battery staple"}).OK()
	e.HTTP("GET /me", token(made.Token)).OK()

	b.post("POST /confirm-password", confirmInput{"battery staple"}).OK()
	bob := e.browser()
	bob.post("POST /login", users.LoginInput{Email: "bob@example.com", Password: password}).OK()
	bob.confirm()
	target := fmt.Sprintf("DELETE /tokens/%d", list[0].ID)
	bob.send("GET /tokens").OK().JSONEq("[]")
	bob.send(target).Status(404).Code("not_found")
	bob.send("DELETE /tokens").OK().JSON("revoked", 0)
	e.HTTP("GET /me", token(made.Token)).OK()
	b.send(target).OK()
	b.send(target).Status(404)
	e.HTTP("GET /me", token(made.Token)).Status(401)
}

func TestMobileAppTokens(t *testing.T) {
	e := startTokens(t, nil)
	in := tokens.DeviceInput{Email: "ana@example.com", Password: "wrong", Device: "Phone"}
	e.HTTP("POST /tokens/device", origotest.JSON(in)).Status(400).Field("email", failed)
	in.Password = password
	var phone, tablet tokens.CreateOutput
	e.HTTP("POST /tokens/device", origotest.JSON(in)).OK().Decode(&phone)
	e.HTTP("POST /tokens/device", origotest.JSON(in)).OK().Decode(&tablet)
	e.HTTP("GET /both", token(phone.Token)).OK() // every scope by default
	e.HTTP("DELETE /tokens/current", token(phone.Token)).OK()
	e.HTTP("GET /me", token(phone.Token)).Status(401)
	e.HTTP("GET /me", token(tablet.Token)).OK()
	b := e.browser().login(false).confirm()
	b.send("DELETE /tokens").OK().JSON("revoked", 1)
	e.HTTP("GET /me", token(tablet.Token)).Status(401)
	b.send("DELETE /tokens/current").Status(404)
}

// An Authorization header takes the place of the cookies, whatever is in it.
func TestAuthorizationHeaderBeatsTheCookies(t *testing.T) {
	e := startTokens(t, nil)
	ana := e.token(&e.ana)
	gone := e.token(&e.ana)
	e.db(func(ctx context.Context) error { return gone.Token.Revoke(ctx) })
	bob := e.browser()
	bob.post("POST /login", users.LoginInput{Email: "bob@example.com", Password: password, Remember: true}).OK()
	for range 2 {
		bob.send("GET /me", bearer(ana)).OK().JSON("name", "Ana")
		bob.send("GET /who", bearer(ana)).OK().JSON("name", "Ana")
		for header, want := range map[string]string{
			"Bearer " + gone.PlainText(): `Bearer error="invalid_token"`, "Bearer nonsense": `Bearer error="invalid_token"`,
			"Bearer " + ana.PlainText() + "0": `Bearer error="invalid_token"`, "Basic YTpi": "Bearer", "": "Bearer",
		} {
			for _, target := range []string{"GET /me", "GET /posts/1", "GET /who"} {
				r := bob.send(target, origotest.Header("Authorization", header))
				if len(r.Headers.Values("Set-Cookie")) != 0 {
					t.Errorf("%s with %.16q sent a cookie", target, header)
				}
				switch target {
				case "GET /me":
					r.Status(401).Code("unauthenticated").Header("WWW-Authenticate", want)
				case "GET /posts/1":
					r.Status(404) // a draft
				default:
					r.OK().JSON("name", "guest").Header("WWW-Authenticate", "")
				}
			}
		}
		bob.send("GET /me").OK().JSON("name", "Bob")
		bob.forgetSession() // then the remember cookie is left
	}
	bob.send("GET /me", bearer(ana), bearer(ana)).Status(401).Header("WWW-Authenticate", `Bearer error="invalid_token"`)
	e.HTTP("GET /me").Status(401).Header("WWW-Authenticate", "Bearer")
	for _, header := range []string{"Bearer " + ana.PlainText(), "Basic YTpi"} {
		r := e.HTTP("POST /login", origotest.Header("Authorization", header), origotest.JSON(users.LoginInput{Email: "ana@example.com", Password: password}))
		r.Status(400).Code("session_required").Category(core.CategoryInvalid)
		if !strings.Contains(r.Err.Message, "without an Authorization header") {
			t.Errorf("message = %q", r.Err.Message)
		}
	}
}

// What the docs of the package say about a proxy that asks for HTTP Basic credentials.
func TestSessionBehindABasicProxy(t *testing.T) {
	dropBasic := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if _, _, ok := r.BasicAuth(); ok {
				r.Header.Del("Authorization")
			}
			next.ServeHTTP(w, r)
		})
	}
	basic := origotest.Header("Authorization", "Basic YTpi")
	login := origotest.JSON(users.LoginInput{Email: "ana@example.com", Password: password})
	e := start(t, setup{configure: func(o *origo.Config, c *auth.Config) {
		tokensOn(o, c)
		h := origo.Section[web.Config](o)
		h.Middleware = append(h.Middleware, dropBasic)
	}, routes: tokenRoutes})
	b := e.browser()
	b.send("POST /login", basic, login).OK()
	b.send("GET /me", basic).OK().JSON("name", "Ana")
	b.send("GET /me", bearer(e.token(&e.bob))).OK().JSON("name", "Bob")
	b.send("POST /login", token("nonsense"), login).Status(400).Code("session_required")
}

// The session of the cookie may be another user's than the token.
func TestTokenHasNoSession(t *testing.T) {
	clock := origotest.FreezeTime(time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC))
	e := start(t, setup{configure: tokensOn, options: []origotest.Option{origotest.WithClock(clock)}, routes: func(a *app.App) {
		tokenRoutes(a)
		a.WithAuth().HTTP("POST /cart").WS("cart").Command(func(ctx context.Context, _ core.NoInput) (name, core.NoErrors) {
			before := session.ValueOr(ctx, "cart", "empty")
			session.Put(ctx, "cart", auth.User[models.User](ctx).Name)
			return name{fmt.Sprintf("%v %q %s", session.HasSession(ctx), session.UserID(ctx), before)}, nil
		})
	}})
	bobs := e.token(&e.bob)
	const none = `false "" empty`
	b := e.browser().login(false)
	clock.Travel(time.Hour)
	b.send("POST /cart", bearer(bobs)).OK().JSON("name", none).Header("Set-Cookie", "").Header("Vary", "")
	b.send("POST /cart").OK().JSON("name", fmt.Sprintf(`true "%d" empty`, e.ana.ID))
	b.send("POST /cart").OK().JSON("name", fmt.Sprintf(`true "%d" Ana`, e.ana.ID))

	// Nor does the end of that session change anything for a connection of the token.
	srv := httptest.NewServer(handler(t, e.app))
	defer srv.Close()
	conn := dial(t, srv, "Cookie: "+sessionCookie+"="+b.jar[sessionCookie].Value+"\r\nAuthorization: Bearer "+bobs.PlainText())
	want, err := json.Marshal(none)
	if err != nil {
		t.Fatal(err)
	}
	conn.expect(t, "cart", string(want))
	b.send("POST /logout").OK()
	conn.expect(t, "cart", string(want))
}

// As in Laravel for Go: a mobile app may change the password.
func TestTokenChangesThePassword(t *testing.T) {
	changed := 0
	type input struct {
		users.UpdatePasswordInput
		User models.User `ext:"auth"`
	}
	e := start(t, setup{configure: tokensOn, routes: func(a *app.App) {
		tokenRoutes(a)
		a.HTTP("PUT /device/password").WS("password").Command(func(ctx context.Context, in input) (name, core.NoErrors) {
			if err := auth.UpdatePassword(ctx, in.Password); err != nil {
				return name{}, err
			}
			if !auth.CheckPassword(ctx, in.Password) {
				t.Error("the call still sees the old password")
			}
			for operation, err := range map[string]error{
				"Login": auth.Login(ctx, &in.User, false), "Attempt": auth.Attempt(ctx, in.User.Email, in.Password, false),
				"Logout": auth.Logout(ctx), "LogoutCurrentDevice": auth.LogoutCurrentDevice(ctx),
				"LogoutOtherDevices": auth.LogoutOtherDevices(ctx, in.Password), "ConfirmPassword": auth.ConfirmPassword(ctx, in.Password),
			} {
				if err == nil {
					t.Errorf("%s succeeded without a session", operation)
				}
			}
			return name{fmt.Sprint(auth.User[models.User](ctx).Name, " ", auth.CurrentToken(ctx).Name)}, nil
		})
		a.On(auth.Event[auth.OtherDevicesLoggedOut[models.User]]()).Command(func(context.Context, auth.OtherDevicesLoggedOut[models.User]) (core.NoOutput, core.NoErrors) {
			changed++
			return core.NoOutput{}, nil
		})
	}})
	phone, tablet := e.token(&e.ana, auth.WithScopes("password")), e.token(&e.ana)
	b := e.browser().login(true)
	srv := httptest.NewServer(handler(t, e.app))
	defer srv.Close()
	page, mobile := b.dial(srv), dial(t, srv, "Authorization: Bearer "+phone.PlainText())
	mobile.expect(t, "me", `"name":"Ana"`)

	const next = "battery staple"
	e.HTTP("PUT /device/password", bearer(phone), origotest.JSON(users.UpdatePasswordInput{CurrentPassword: "wrong", Password: next})).
		Status(400).Field("current_password", "The password is incorrect.")
	page.expect(t, "me", `"name":"Ana"`)
	r := e.HTTP("PUT /device/password", bearer(phone), origotest.JSON(users.UpdatePasswordInput{CurrentPassword: password, Password: next})).
		OK().JSON("name", "Ana CI").Header("Set-Cookie", "")
	if changed != 1 {
		t.Errorf("OtherDevicesLoggedOut was dispatched %d times: %s", changed, r.Body)
	}
	page.expectRevoked(t)
	b.send("GET /me").Status(401)
	b.forgetSession().send("GET /me").Status(401)
	b.post("POST /login", users.LoginInput{Email: "ana@example.com", Password: next}).OK()
	e.HTTP("GET /me", bearer(tablet)).OK()

	if got := mobile.call(t, "password", fmt.Sprintf(`{"current_password":%q,"password":%q}`, next, password)); !strings.Contains(got, `"name":"Ana CI"`) {
		t.Errorf("password = %s", got)
	}
	b.send("GET /me").Status(401)
}

func TestTokenChangesThePasswordOfAUserWhoIsGone(t *testing.T) {
	e := start(t, setup{configure: func(o *origo.Config, c *auth.Config) { tokensOn(o, c); c.Users = &suspendingUsers{} }, routes: func(a *app.App) {
		a.WithAuth().HTTP("PUT /device/password").Command(func(ctx context.Context, _ core.NoInput) (name, core.NoErrors) {
			err := auth.UpdatePassword(ctx, "battery staple")
			return name{fmt.Sprint(auth.Check(ctx), auth.CurrentToken(ctx) != nil)}, err
		})
	}})
	e.HTTP("PUT /device/password", bearer(e.token(&e.bob))).OK().JSON("name", "false false")
}

func TestTokenScopes(t *testing.T) {
	e := startTokens(t, nil)
	const both = `scope="orders:read orders:write"`
	read, write := e.token(&e.ana, auth.WithScopes("orders:read")), e.token(&e.ana, auth.WithScopes("orders:write", "profile"))
	all, none := e.token(&e.ana), e.token(&e.ana, auth.WithScopes())
	for _, tc := range []struct {
		target      string
		read, write bool
		scopes      string
		denied      string
	}{
		{"GET /orders", true, false, `scope="orders:read"`, `scope="orders:read"`},
		{"GET /both", false, false, both, ""},
		{"PUT /orders", false, false, both, both},
		{"POST /orders", false, true, `scope="orders:write orders:admin"`, `scope="orders:write orders:admin"`},
	} {
		for name, call := range map[string]struct {
			token *auth.NewAccessToken
			ok    bool
		}{"read": {read, tc.read}, "write": {write, tc.write}, "all": {all, true}, "none": {none, false}} {
			r := e.HTTP(tc.target, bearer(call.token))
			if call.ok {
				r.OK().Header("WWW-Authenticate", "")
				continue
			}
			r.Status(403).Code("insufficient_scope").Category(core.CategoryForbidden)
			if got, want := r.Headers.Get("WWW-Authenticate"), `Bearer error="insufficient_scope", `; !strings.HasPrefix(got, want+tc.denied) {
				t.Errorf("%s with %s: %s", tc.target, name, got)
			}
			if r.Err.Message != "Invalid scope provided." {
				t.Errorf("message = %q", r.Err.Message)
			}
		}
		e.HTTP(tc.target).Status(401).Header("WWW-Authenticate", "Bearer "+tc.scopes)
		e.HTTP(tc.target, token("nonsense")).Status(401).Header("WWW-Authenticate", `Bearer error="invalid_token", `+tc.scopes)
		e.browser().login(false).send(tc.target).OK()
	}
}

// As in Laravel for Go: scopes only count where a command asks for one.
func TestScopeOfABranch(t *testing.T) {
	type input struct {
		User models.User `ext:"auth"`
	}
	show := func(_ context.Context, in input) (name, core.NoErrors) { return name{in.User.Name}, nil }
	e := start(t, setup{configure: tokensOn, routes: func(a *app.App) {
		a.HTTP("PUT /open").Command(show)
		account := a.RequireScopes("account").Branch()
		account.HTTP("PUT /email").Command(show)
		account.RequireScopes("orders:read").HTTP("PUT /phone").Command(show)
	}})
	for _, tc := range []struct {
		options      []auth.TokenOption
		email, phone int
	}{
		{nil, 200, 200},
		{[]auth.TokenOption{auth.WithScopes()}, 403, 403},
		{[]auth.TokenOption{auth.WithScopes("orders:read")}, 403, 403},
		{[]auth.TokenOption{auth.WithScopes("account")}, 200, 403},
	} {
		made := e.token(&e.ana, tc.options...)
		e.HTTP("PUT /open", bearer(made)).OK()
		e.HTTP("PUT /email", bearer(made)).Status(tc.email)
		e.HTTP("PUT /phone", bearer(made)).Status(tc.phone)
	}
	e.browser().login(false).send("PUT /phone").OK()
}

func TestTokenCan(t *testing.T) {
	var got []bool
	e := start(t, setup{configure: tokensOn, routes: func(a *app.App) {
		a.Public().HTTP("GET /can").CLI("can").Command(func(ctx context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
			ana, bob := models.User{ID: 1}, models.User{ID: 2}
			got = []bool{
				auth.TokenCan(ctx, "a"), auth.TokenCan(ctx, "b"), auth.TokenCanFor(ctx, &ana, "a"), auth.TokenCanFor(ctx, &ana, "b"),
				auth.TokenCanFor(ctx, &bob, "b"), auth.TokenCanFor[models.User](ctx, nil, "a"), auth.CurrentToken(ctx) != nil,
			}
			if current := auth.CurrentToken(ctx); current != nil {
				current.Scopes[0] = "b" // a copy
			}
			return core.NoOutput{}, nil
		})
	}})
	limited := e.token(&e.ana, auth.WithScopes("a"))
	acting := authtest.ActingAs(t.Context(), &e.ana, authtest.WithScopes("a"))
	for i, tc := range []struct {
		run  func()
		want []bool
	}{
		{func() { e.HTTP("GET /can", bearer(limited)).OK() }, []bool{true, false, true, false, true, false, true}},
		{func() { e.HTTP("GET /can", acting).OK() }, []bool{true, false, true, false, true, false, false}},
		{func() { e.HTTP("GET /can", authtest.ActingAs(t.Context(), &e.ana)).OK() }, []bool{true, true, true, true, true, false, false}},
		{func() { e.browser().login(false).send("GET /can").OK() }, []bool{true, true, true, true, true, false, false}},
		{func() { e.HTTP("GET /can").OK() }, []bool{false, false, true, true, true, false, false}},
		{func() { e.CLI("can").OK() }, []bool{false, false, true, true, true, false, false}},
	} {
		if tc.run(); fmt.Sprint(got) != fmt.Sprint(tc.want) {
			t.Errorf("%d: %v, want %v", i, got, tc.want)
		}
	}
}

func TestActingAsWithScopes(t *testing.T) {
	e := startTokens(t, nil)
	as := func(options ...authtest.Option) origotest.RequestOption {
		return authtest.ActingAs(t.Context(), &e.ana, options...)
	}
	e.HTTP("GET /orders", as(authtest.WithScopes("profile"))).Status(403)
	e.HTTP("GET /orders", as(authtest.WithScopes())).Status(403)
	e.HTTP("GET /orders", as(authtest.WithScopes("orders:read"))).OK()
	e.HTTP("GET /orders", as(authtest.WithScopes("*"))).OK()
	e.HTTP("GET /orders", as()).OK()
	e.MCP("orders_list", nil, as(authtest.WithScopes("profile"))).Category(core.CategoryForbidden)
}

func TestTokenExpiryAndPrune(t *testing.T) {
	clock := origotest.FreezeTime(time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC))
	e := startTokens(t, clock)
	e.prune("No expired personal access tokens found.")
	forever, hour, now := e.token(&e.ana), e.token(&e.ana, auth.ExpiresIn(time.Hour)), e.token(&e.bob, auth.ExpiresIn(0))
	e.HTTP("GET /me", bearer(now)).Status(401)
	clock.Travel(time.Hour - time.Microsecond)
	e.HTTP("GET /me", bearer(hour)).OK()
	clock.Travel(time.Microsecond)
	e.HTTP("GET /me", bearer(hour)).Status(401).Header("WWW-Authenticate", `Bearer error="invalid_token"`)
	e.HTTP("GET /me", bearer(forever)).OK()

	left := func() (n int64) {
		e.db(func(ctx context.Context) (err error) { n, err = db.Table("personal_access_tokens").Count(ctx); return })
		return n
	}
	clock.Travel(23 * time.Hour)
	e.prune("No expired personal access tokens found.")
	if n := left(); n != 3 {
		t.Errorf("%d tokens left after exactly 24 hours", n)
	}
	clock.Travel(time.Microsecond)
	e.prune("1 expired personal access token deleted.")
	e.prune("1 expired personal access token deleted.", "--hours=0")
	if n := left(); n != 1 {
		t.Errorf("%d tokens left", n)
	}
	e.CLI("auth:prune-tokens", "--hours=-1").Category(core.CategoryInvalid)
	e.CLI("auth:prune-tokens", "--hours=9999999999").Category(core.CategoryInvalid)
	e.HTTP("GET /me", bearer(forever)).OK()

	off := start(t, setup{configure: sessionOnly})
	off.prune("Personal access tokens aren't enabled.")
}

func TestLastUsedAtIsWrittenOnceAMinute(t *testing.T) {
	clock := origotest.FreezeTime(time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC))
	e := startTokens(t, clock)
	made := e.token(&e.ana)
	used := func() time.Time {
		var token *auth.PersonalAccessToken
		e.db(func(ctx context.Context) (err error) { token, err = auth.FindToken(ctx, &e.ana, made.Token.ID); return })
		if token.LastUsedAt == nil {
			return time.Time{}
		}
		return token.LastUsedAt.UTC()
	}
	if !used().IsZero() {
		t.Error("a new token was used")
	}
	first := clock.Now()
	e.HTTP("GET /me", bearer(made)).OK()
	clock.Travel(time.Minute - 1)
	e.d.Reset()
	var calls sync.WaitGroup
	for range 4 {
		calls.Go(func() { e.HTTP("GET /me", bearer(made)).OK() })
	}
	calls.Wait()
	if got := used(); !got.Equal(first) || e.d.Stats().Writes != 0 {
		t.Errorf("last_used_at = %v", got)
	}
	clock.Travel(1)
	e.HTTP("GET /me", bearer(made)).OK()
	if got := used(); !got.Equal(first.Add(time.Minute)) {
		t.Errorf("last_used_at = %v", got)
	}

	// It is no reason to refuse a call, and the log says why without the token.
	var log strings.Builder
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&log, nil)))
	defer slog.SetDefault(previous)
	clock.Travel(time.Minute)
	e.db(func(ctx context.Context) error {
		refuse := "CREATE TRIGGER refuse BEFORE UPDATE ON personal_access_tokens BEGIN SELECT RAISE(ABORT, 'no'); END"
		if d, err := db.DialectOf(ctx); err != nil {
			return err
		} else if d == db.Postgres {
			refuse = "ALTER TABLE personal_access_tokens ADD CHECK (last_used_at IS NULL) NOT VALID"
		}
		_, err := db.Exec(ctx, refuse)
		return err
	})
	e.HTTP("GET /me", bearer(made)).OK()
	if out := log.String(); !strings.Contains(out, "the last use of a token can't be stored") || strings.Contains(out, made.PlainText()) {
		t.Errorf("log = %s", out)
	}
}

func TestTokensThatFail(t *testing.T) {
	e := startTokens(t, nil)
	made := e.token(&e.ana)
	plain := made.PlainText()

	// A bad checksum costs no query.
	e.d.Reset()
	e.HTTP("GET /me", token(plain[:len(plain)-1]+"x")).Status(401)
	if s := e.d.Stats(); len(s.Statements) != 0 {
		t.Errorf("queries: %q", s.Statements)
	}

	// A failing database is not a guest, and nothing logged has the token.
	var log strings.Builder
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&log, nil)))
	defer slog.SetDefault(previous)
	e.db(func(ctx context.Context) error {
		_, err := db.Exec(ctx, "ALTER TABLE personal_access_tokens RENAME TO gone")
		return err
	})
	e.HTTP("GET /me", token(plain)).Status(500)
	e.HTTP("GET /who", token(plain)).Status(500)
	if out := log.String(); out == "" || strings.Contains(out, plain[5:20]) {
		t.Errorf("log = %s", out)
	}
}

// A token ends with its user, whether the row or only Users lets go of them.
func TestTokenOfAUserWhoIsGone(t *testing.T) {
	store := &suspendingUsers{}
	e := start(t, setup{configure: func(o *origo.Config, c *auth.Config) { tokensOn(o, c); c.Users = store }, routes: tokenRoutes})
	made := e.token(&e.bob)
	e.HTTP("GET /me", bearer(made)).OK().JSON("name", "Bob")
	store.suspended.Store(true)
	e.HTTP("GET /me", bearer(made)).Status(401)
	store.suspended.Store(false)
	e.db(func(ctx context.Context) error { return model.Delete(ctx, &e.bob) })
	e.HTTP("GET /me", bearer(made)).Status(401)
}

func TestTokensNeedTheSetting(t *testing.T) {
	e := start(t, setup{configure: sessionOnly, routes: tokenRoutes})
	e.db(func(ctx context.Context) error {
		if _, err := auth.CreateToken(ctx, &e.ana, "x"); err == nil || !strings.Contains(err.Error(), "AUTH_TOKENS=true") {
			t.Errorf("CreateToken = %v", err)
		}
		return nil
	})
	// Then the header means nothing.
	b := e.browser().login(false)
	b.send("GET /me", token("anything")).OK().Header("WWW-Authenticate", "")
	e.HTTP("GET /orders").Status(401).Header("WWW-Authenticate", "")

	e = startTokens(t, nil)
	e.db(func(ctx context.Context) error {
		if _, err := auth.CreateToken[models.User](ctx, nil, "x"); err == nil {
			t.Error("CreateToken took a nil user")
		}
		return nil
	})
}

func TestTokenEnvironment(t *testing.T) {
	o := options(setup{configure: sessionOnly})
	o.Env = o.Env.With(map[string]string{"AUTH_TOKENS": "true", "AUTH_TOKEN_PREFIX": "with space"})
	if _, err := origo.New(o); err == nil || !strings.Contains(err.Error(), "TokenPrefix may have only") || strings.Contains(err.Error(), "with space") {
		t.Errorf("New = %v", err)
	}
	o.Env = o.Env.With(map[string]string{"AUTH_TOKEN_PREFIX": "blog_"})
	if _, err := origo.New(o); err != nil {
		t.Error(err)
	}
}

// Config.Guard serves the requests without an Authorization header.
func TestTokensComeBeforeTheRequestGuards(t *testing.T) {
	type key struct {
		Key string `http:"header=X-Key"`
	}
	e := start(t, setup{routes: tokenRoutes, configure: func(_ *origo.Config, c *auth.Config) {
		c.Tokens = true
		c.Guard = auth.Via(func(ctx context.Context, in key) (*models.User, error) {
			user, err := apitokens.User(ctx, apitokens.Token{Header: in.Key})
			return user, err
		}).OrSession()
	}})
	made, key1 := e.token(&e.bob, auth.WithScopes("profile")), origotest.Header("X-Key", anaToken)
	e.HTTP("GET /me", key1).OK().JSON("name", "Ana")
	e.HTTP("GET /orders", key1).OK() // it has every scope
	e.HTTP("GET /me", key1, bearer(made)).OK().JSON("name", "Bob")
	e.HTTP("GET /me", key1, token("nonsense")).Status(401)
	e.browser().login(false).send("GET /me").OK().JSON("name", "Ana")
}

func TestTokenIsTheUserOfListenersAndNestedCalls(t *testing.T) {
	var seen []string
	var who *core.Command[viewer, name]
	e := start(t, setup{configure: tokensOn, routes: func(a *app.App) {
		who = a.Command(func(ctx context.Context, in viewer) (name, core.NoErrors) {
			return name{fmt.Sprint(in.User != nil, auth.CurrentToken(ctx) != nil, auth.TokenCan(ctx, "b"))}, nil
		})
		a.Public().HTTP("GET /nested").Command(func(ctx context.Context, _ core.NoInput) (name, core.NoErrors) {
			out, err := who.Call(ctx, viewer{})
			return out, err
		})
		a.On(auth.Event[auth.UserAuthenticated[models.User]]()).Command(func(_ context.Context, in struct {
			auth.UserAuthenticated[models.User]
			Viewer *models.User `ext:"auth"`
		}) (core.NoOutput, core.NoErrors) {
			seen = append(seen, in.Viewer.Name)
			return core.NoOutput{}, nil
		})
	}})
	made := e.token(&e.ana, auth.WithScopes("a"))
	e.HTTP("GET /me", bearer(made)).OK()
	e.HTTP("GET /nested", bearer(made)).OK().JSON("name", "true true false")
	e.HTTP("GET /nested", token("nonsense")).OK().JSON("name", "false false false")
	if strings.Join(seen, " ") != "Ana Ana" {
		t.Errorf("listener saw %q", seen)
	}
}

// Revoking in a transaction takes effect with its commit.
func TestRevokeInATransaction(t *testing.T) {
	e := startTokens(t, nil)
	made := e.token(&e.ana)
	rollback := errors.New("roll back")
	e.db(func(ctx context.Context) error {
		err := db.Transaction(ctx, func(ctx context.Context) error {
			if n, err := auth.RevokeAllTokens(ctx, &e.ana); err != nil || n != 1 {
				t.Errorf("RevokeAllTokens = %d, %v", n, err)
			}
			return rollback
		})
		if !errors.Is(err, rollback) {
			return err
		}
		return nil
	})
	e.HTTP("GET /me", bearer(made)).OK()
}

func TestRevokingClosesTheConnectionsOfTheToken(t *testing.T) {
	e := startTokens(t, nil)
	srv := httptest.NewServer(handler(t, e.app))
	defer srv.Close()
	open := func(token *auth.NewAccessToken) wsConn {
		c := dial(t, srv, "Authorization: Bearer "+token.PlainText())
		c.expect(t, "me", `"name":"Ana"`)
		return c
	}
	one, two, three := e.token(&e.ana), e.token(&e.ana, auth.WithScopes("orders:read")), e.token(&e.ana)
	a, b, c := open(one), open(two), open(three)
	browser := e.browser().login(false).confirm()
	page := browser.dial(srv)

	b.expect(t, "orders.list", `"name":"Ana"`)
	bad := dial(t, srv, "Cookie: "+sessionCookie+"="+browser.jar[sessionCookie].Value+"\r\nAuthorization: Bearer nonsense")
	bad.expect(t, "me", `"unauthenticated"`)

	browser.send(fmt.Sprintf("DELETE /tokens/%d", one.Token.ID)).OK()
	a.expectRevoked(t)
	b.expect(t, "me", `"name":"Ana"`)
	c.expect(t, "me", `"name":"Ana"`)
	browser.send("DELETE /tokens").OK().JSON("revoked", 2)
	b.expectRevoked(t)
	c.expectRevoked(t)
	page.expect(t, "me", `"name":"Ana"`)
	bad.expect(t, "me", `"unauthenticated"`)
	dial(t, srv, "Authorization: Bearer "+two.PlainText()).expect(t, "me", `"unauthenticated"`)
}

// An instance that missed the message closes the connection at its next check.
func TestMissedRevocationClosesTheConnection(t *testing.T) {
	b := &slowBroker{core.NewMemoryBroker(), make(chan struct{})}
	e := start(t, setup{configure: tokensOn, routes: tokenRoutes, options: []origotest.Option{withBroker(b)}})
	srv := httptest.NewServer(handler(t, e.app))
	defer srv.Close()
	made := e.token(&e.ana)
	e.d.Reset()
	conn := dial(t, srv, "Authorization: Bearer "+made.PlainText())
	for deadline := time.Now().Add(5 * time.Second); !strings.Contains(strings.Join(e.d.Stats().Statements, "\n"), `FROM "users"`); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the connection never checked its token")
		}
	}
	e.db(func(ctx context.Context) error {
		_, err := db.Exec(ctx, "DELETE FROM personal_access_tokens")
		return err
	})
	close(b.release)
	conn.expectRevoked(t)
}

func TestTokensOnEveryChannel(t *testing.T) {
	server := grpc.New(grpc.Config{})
	e := start(t, setup{configure: func(o *origo.Config, c *auth.Config) {
		tokensOn(o, c)
		o.Channels = append(o.Channels, server)
	}, routes: func(a *app.App) {
		tokenRoutes(a)
		a.RequireScopes("orders:read").GRPC("blog.v1.Orders/Touch").Command(done)
	}})
	read, other := e.token(&e.ana, auth.WithScopes("orders:read")), e.token(&e.ana, auth.WithScopes("profile"))

	e.MCP("orders_list", nil, bearer(read)).OK().JSON("name", "Ana")
	e.MCP("orders_list", nil, bearer(other)).Category(core.CategoryForbidden).Code("insufficient_scope")
	e.MCP("orders_list", nil, token("nonsense")).Category(core.CategoryUnauthenticated)
	e.MCP("orders_list", nil).Category(core.CategoryUnauthenticated)

	srv := httptest.NewServer(handler(t, e.app))
	defer srv.Close()
	dial(t, srv, "Authorization: Bearer "+read.PlainText()).expect(t, "orders.list", `"name":"Ana"`)
	dial(t, srv, "Authorization: Bearer "+other.PlainText()).expect(t, "orders.list", `"insufficient_scope"`)
	dial(t, srv, "X-None: 1").expect(t, "orders.list", `"unauthenticated"`)
	// A Public command that does not take the user finds that of a token.
	dial(t, srv, "Authorization: Bearer "+other.PlainText()).expect(t, "who", `"name":"Ana"`)
	r := e.HTTP("POST /mcp", bearer(other), origotest.JSON(map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": "who", "arguments": map[string]any{}},
	}))
	if !strings.Contains(string(r.Body), "Ana") {
		t.Errorf("who on MCP = %s", r.Body)
	}

	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	served := make(chan error, 1)
	go func() { served <- server.ServeListener(ctx, listener) }()
	defer func() {
		cancel()
		if err := <-served; err != nil {
			t.Error(err)
		}
	}()
	cc, err := googlegrpc.NewClient(listener.Addr().String(), googlegrpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	defer cc.Close()
	for header, want := range map[string]codes.Code{
		"Bearer " + read.PlainText(): codes.OK, "Bearer " + other.PlainText(): codes.PermissionDenied,
		"Bearer nonsense": codes.Unauthenticated, "": codes.Unauthenticated,
	} {
		ctx := t.Context()
		if header != "" {
			ctx = metadata.AppendToOutgoingContext(ctx, "authorization", header)
		}
		if err := cc.Invoke(ctx, "/blog.v1.Orders/Touch", &emptypb.Empty{}, &emptypb.Empty{}); status.Code(err) != want {
			t.Errorf("gRPC with %.10q = %v, want %v", header, err, want)
		}
	}
}

func TestOpenAPIHasTheBearerScheme(t *testing.T) {
	e := startTokens(t, nil)
	spec, err := web.Spec(e.app)
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Paths map[string]map[string]struct {
			Security []map[string][]string
		}
		Components struct {
			SecuritySchemes map[string]struct{ Type, Scheme string }
		}
	}
	if err := json.Unmarshal(spec, &doc); err != nil {
		t.Fatal(err)
	}
	if s := doc.Components.SecuritySchemes["bearer"]; s.Type != "http" || s.Scheme != "bearer" {
		t.Errorf("schemes = %v", doc.Components.SecuritySchemes)
	}
	for op, want := range map[string]string{
		"get /orders": "[map[bearer:[]]]", "get /me": "[map[bearer:[]]]", "get /posts/{id}": "[map[bearer:[]] map[]]",
		"post /login": "[]", "get /who": "[]", "post /tokens": "[]", "delete /tokens/{id}": "[]", "delete /tokens/current": "[map[bearer:[]]]",
	} {
		method, path, _ := strings.Cut(op, " ")
		if got := fmt.Sprint(doc.Paths[path][method].Security); got != want {
			t.Errorf("security of %s = %s, want %s", op, got, want)
		}
	}
	if strings.Contains(string(spec), "Authorization") {
		t.Error("the header is a parameter too")
	}
}
