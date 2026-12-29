package authe2e_test

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/auth"
	"github.com/go-origo/origo/auth/authtest"
	"github.com/go-origo/origo/cache"
	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/cron"
	db "github.com/go-origo/origo/database"
	"github.com/go-origo/origo/database/dbtest"
	"github.com/go-origo/origo/database/model"
	"github.com/go-origo/origo/database/sqlite"
	"github.com/go-origo/origo/hash"
	"github.com/go-origo/origo/session"
	sessiondb "github.com/go-origo/origo/session/database"
	origotest "github.com/go-origo/origo/testing"
	"github.com/go-origo/origo/web"
	"github.com/go-origo/origo/web/middleware"

	"github.com/go-origo/origo/auth/internal/authe2e/apitokens"
	"github.com/go-origo/origo/auth/internal/authe2e/app"
	"github.com/go-origo/origo/auth/internal/authe2e/bootstrap"
	"github.com/go-origo/origo/auth/internal/authe2e/models"
	"github.com/go-origo/origo/auth/internal/authe2e/posts"
	"github.com/go-origo/origo/auth/internal/authe2e/routes"
	"github.com/go-origo/origo/auth/internal/authe2e/users"
)

const (
	password = "correct horse"
	anaToken = "ana's token"
	failed   = "These credentials do not match our records."
)

// target is where the tests keep users and sessions.
var target = struct{ database, sessions, sessionURL string }{sqlite.Memory, session.Memory, ""}

// TestMain runs the tests on SQLite, then on PostgreSQL and with the sessions in Redis if
// there is a server for them.
func TestMain(m *testing.M) {
	code := m.Run()
	lite := target
	if dsn := os.Getenv("ORIGO_TEST_POSTGRES_DSN"); dsn != "" {
		fmt.Println("=== the same on PostgreSQL")
		target.database = dsn
		code = max(code, m.Run())
	}
	if url := os.Getenv("ORIGO_TEST_REDIS_URL"); url != "" {
		fmt.Println("=== the same with sessions in Redis")
		target = lite
		target.sessions, target.sessionURL = "redis", url
		code = max(code, m.Run())
	}
	os.Exit(code)
}

type env struct {
	*origotest.Client
	t        *testing.T
	d        *dbtest.DB
	app      *app.App
	ana, bob models.User
	post     models.Post // a draft of Ana's
}

type setup struct {
	configure func(*origo.Config, *auth.Config)
	routes    func(*app.App)
	options   []origotest.Option
	noKey     bool
}

func options(s setup) origo.Options[app.App] {
	o := bootstrap.Options()
	vars := map[string]string{
		"DATABASE_URL": target.database, "HASH_DRIVER": "bcrypt", "HASH_BCRYPT_COST": "4",
		"SESSION_DRIVER": target.sessions, "SESSION_URL": target.sessionURL, "SESSION_PREFIX": rand.Text() + ":",
	}
	if !s.noKey {
		vars["HASH_KEY"] = base64.StdEncoding.EncodeToString([]byte("0123456789abcdef0123456789abcdef"))
	}
	o.Env = origo.NewEnv(vars)
	configure := o.Configure
	o.Configure = func(cfg *origo.Config, e *origo.Env) {
		configure(cfg, e)
		if s.configure != nil {
			s.configure(cfg, origo.Section[auth.Config](cfg))
		}
	}
	return o
}

func start(t *testing.T, s setup) *env {
	t.Helper()
	e := &env{t: t}
	o := options(s)
	o.Register = func(a *app.App) {
		e.app = a
		routes.Register(a)
		if s.routes != nil {
			s.routes(a)
		}
	}
	o, e.d = dbtest.Isolate(t, o)
	e.Client = origotest.New(t, o, s.options...)
	e.CLI("migrate", "--yes").OK()
	e.db(func(ctx context.Context) error {
		h, err := hash.Make(ctx, password)
		if err != nil {
			return err
		}
		token := apitokens.Hash(anaToken)
		e.ana = models.User{Name: "Ana", Email: "ana@example.com", Password: h, APIToken: &token}
		e.bob = models.User{Name: "Bob", Email: "bob@example.com", Password: h}
		for _, u := range []*models.User{&e.ana, &e.bob} {
			if err := model.Create(ctx, u); err != nil {
				return err
			}
		}
		e.post = models.Post{UserID: e.ana.ID, Title: "Hello", Draft: true}
		return model.Create(ctx, &e.post)
	})
	return e
}

func (e *env) db(f func(context.Context) error) {
	e.t.Helper()
	if err := e.d.Setup(f); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) reload(u models.User) models.User {
	e.t.Helper()
	var fresh models.User
	e.db(func(ctx context.Context) (err error) { fresh, err = model.Find[models.User](ctx, u.ID); return })
	return fresh
}

// breakUsers makes every query for a user fail.
func (e *env) breakUsers() {
	e.t.Helper()
	e.db(func(ctx context.Context) error {
		_, err := db.Exec(ctx, "ALTER TABLE users RENAME TO gone")
		return err
	})
}

// browser keeps cookies.
type browser struct {
	e   *env
	jar map[string]*http.Cookie
}

func (e *env) browser() *browser { return &browser{e, map[string]*http.Cookie{}} }

func (b *browser) send(target string, opts ...origotest.RequestOption) *origotest.Result {
	b.e.t.Helper()
	for _, c := range b.jar {
		opts = append(opts, origotest.Cookie(c))
	}
	r := b.e.HTTP(target, opts...)
	for _, line := range r.Headers.Values("Set-Cookie") {
		c, err := http.ParseSetCookie(line)
		if err != nil {
			b.e.t.Fatal(err)
		}
		if c.MaxAge < 0 {
			delete(b.jar, c.Name)
		} else {
			b.jar[c.Name] = c
		}
	}
	return r
}

func (b *browser) post(target string, body any) *origotest.Result {
	b.e.t.Helper()
	return b.send(target, origotest.JSON(body))
}

func (b *browser) login(remember bool) *browser {
	b.e.t.Helper()
	b.post("POST /login", users.LoginInput{Email: "ana@example.com", Password: password, Remember: remember}).OK()
	return b
}

const sessionCookie, rememberCookie = "origo_session", "remember_web"

func (b *browser) has(name string) bool { return b.jar[name] != nil }

func token(s string) origotest.RequestOption { return origotest.Header("Authorization", "Bearer "+s) }

func sessionOnly(_ *origo.Config, c *auth.Config) { c.Guard = nil }

func TestLogin(t *testing.T) {
	e := start(t, setup{configure: sessionOnly})
	b := e.browser()
	b.send("GET /me").Status(401).Code("unauthenticated")
	b.send("POST /logout").Status(401)

	r := b.login(false).send("GET /me").OK().JSON("name", "Ana")
	for _, secret := range []string{"assword", "oken", "$2a$"} {
		if strings.Contains(string(r.Body), secret) {
			t.Errorf("the user shows %q: %s", secret, r.Body)
		}
	}
	if b.has(rememberCookie) {
		t.Error("a login without remember sent the cookie")
	}
	before := b.jar[sessionCookie].Value
	if b.login(false); b.jar[sessionCookie].Value == before {
		t.Error("a login kept the session ID")
	}
	old := *b.jar[sessionCookie]
	b.send("POST /logout").OK()
	b.send("GET /me").Status(401)
	e.HTTP("GET /me", origotest.Cookie(&old)).Status(401)

	// The session is only on HTTP and WebSocket.
	e.MCP("login", users.LoginInput{Email: "ana@example.com", Password: password}).Category(core.CategoryInternal)
	e.MCP("me", nil).Category(core.CategoryUnauthenticated)
	e.CLI("me").Category(core.CategoryUnauthenticated)
}

func TestCheckAndAuthenticated(t *testing.T) {
	e := start(t, setup{configure: sessionOnly, routes: func(a *app.App) {
		a.Public().HTTP("GET /check").Command(func(ctx context.Context, _ core.NoInput) (bool, core.NoErrors) {
			return auth.Check(ctx), nil
		})
		a.Public().HTTP("GET /authenticated").Command(func(ctx context.Context, _ core.NoInput) (core.NoOutput, core.Err[auth.Unauthenticated]) {
			err := auth.Authenticated(ctx)
			return core.NoOutput{}, err
		})
	}})
	b := e.browser()
	b.send("GET /check").OK().JSONEq("false")
	b.send("GET /authenticated").Status(401).Code("unauthenticated")
	b.login(false).send("GET /check").OK().JSONEq("true")
	b.send("GET /authenticated").OK()
}

func TestWrongPassword(t *testing.T) {
	e := start(t, setup{})
	b := e.browser()
	wrong := b.post("POST /login", users.LoginInput{Email: "ana@example.com", Password: "wrong"}).Status(422).Code("invalid_input").Field("email", failed)
	nobody := b.post("POST /login", users.LoginInput{Email: "nobody@example.com", Password: "wrong"}).Status(422)
	if string(wrong.Body) != string(nobody.Body) {
		t.Errorf("the answers tell accounts apart:\n%s\n%s", wrong.Body, nobody.Body)
	}
	b.send("GET /me").Status(401)
}

func TestThrottledLogin(t *testing.T) {
	clock := origotest.FreezeTime(time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC))
	e := start(t, setup{options: []origotest.Option{origotest.WithClock(clock)}, routes: func(a *app.App) {
		a.Public().HTTP("POST /login-3").Command(func(ctx context.Context, in users.LoginInput) (core.NoOutput, core.NoErrors) {
			err := auth.AttemptThrottled(ctx, in.Email, in.Password, in.Remember, cache.Limit{Max: 3, Per: time.Minute})
			return core.NoOutput{}, err
		})
		a.Public().HTTP("POST /validate").Command(func(ctx context.Context, in users.LoginInput) (bool, core.NoErrors) {
			user, err := auth.Validate[models.User](ctx, in.Email, in.Password)
			return user != nil, err
		})
	}, configure: func(c *origo.Config, _ *auth.Config) {
		h := origo.Section[web.Config](c)
		h.Middleware = append(h.Middleware, middleware.RealIP(netip.MustParsePrefix("192.0.2.0/24")))
	}})
	b := e.browser()
	try := func(email, pw string) *origotest.Result {
		return b.post("POST /login", users.LoginInput{Email: email, Password: pw})
	}
	try("ana@example.com", "wrong").Status(422)
	try("ana@example.com", password).OK() // clears the count
	for _, email := range []string{"michal@x.pl", "michał@x.pl", "MICHAŁ@x.pl", "michal\u200b@x.pl", "michal\u00ad@x.pl"} {
		try(email, "wrong").Status(422).Field("email", failed)
	}
	const wait = "Too many login attempts. Please try again in 12 seconds."
	r := try("michal@x.pl", "wrong").Status(429).Code("too_many_attempts").Category(core.CategoryLimited).Field("email", wait).Header("Retry-After", "12")
	if r.Err.Message != wait {
		t.Errorf("message = %q", r.Err.Message)
	}
	for _, email := range []string{"ana@example.com", "ANA@example.com", " ana@example.com ", "aná@example.com", "Ána@example.com"} {
		try(email, "wrong").Status(422).Field("email", failed)
	}
	ana := users.LoginInput{Email: "ana@example.com", Password: password}
	b.post("POST /login", ana).Status(429).Field("email", wait)
	b.post("POST /validate", ana).Status(429).Code("too_many_attempts").Field("email", wait).Header("Retry-After", "12")
	try("bob@example.com", password).OK()
	b.post("POST /login-3", ana).OK()                                                                   // another limit counts apart
	b.send("POST /login", origotest.JSON(ana), origotest.Header("X-Forwarded-For", "203.0.113.7")).OK() // so does another network
	b.post("POST /login", ana).Status(429)
	clock.Travel(11 * time.Second)
	b.post("POST /login", ana).Status(429).Field("email", "Too many login attempts. Please try again in 1 second.").Header("Retry-After", "1")
	clock.Travel(time.Second)
	b.post("POST /login", ana).OK()
}

// Validate has the limit of Attempt, and clears it when the password matches.
func TestValidateIsThrottled(t *testing.T) {
	clock := origotest.FreezeTime(time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC))
	var throttled []auth.LoginThrottled
	e := start(t, setup{options: []origotest.Option{origotest.WithClock(clock)}, routes: func(a *app.App) {
		a.Public().HTTP("POST /validate").CLI("validate").Command(func(ctx context.Context, in users.LoginInput) (bool, core.NoErrors) {
			user, err := auth.Validate[models.User](ctx, in.Email, in.Password)
			return user != nil, err
		})
		a.ON(auth.Event[auth.LoginThrottled]()).Command(func(_ context.Context, ev auth.LoginThrottled) (core.NoOutput, core.NoErrors) {
			throttled = append(throttled, ev)
			return core.NoOutput{}, nil
		})
	}})
	try := func(pw string) *origotest.Result {
		return e.HTTP("POST /validate", origotest.JSON(users.LoginInput{Email: "ana@example.com", Password: pw}))
	}
	for range 2 {
		for range 4 {
			try("wrong").OK().JSONEq("false")
		}
		try(password).OK().JSONEq("true")
	}
	for range 5 {
		try("wrong").OK()
	}
	try(password).Status(429)
	e.browser().post("POST /login", users.LoginInput{Email: "ana@example.com", Password: password}).Status(429) // one count for both
	// Where there is no client, the calls share a count of their own.
	for range 5 {
		e.CLI("validate", "--email", "ana@example.com", "--password", "wrong").OK()
	}
	e.CLI("validate", "--email", "ana@example.com", "--password", password).Category(core.CategoryLimited)
	event := auth.LoginThrottled{Login: "ana@example.com", IP: "192.0.2.1", RetryAfter: 12 * time.Second}
	noClient := event
	noClient.IP = ""
	if !slices.Equal(throttled, []auth.LoginThrottled{event, event, noClient}) {
		t.Errorf("events = %+v", throttled)
	}
}

func TestRemember(t *testing.T) {
	clock := origotest.FreezeTime(time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC))
	var via []bool
	e := start(t, setup{options: []origotest.Option{origotest.WithClock(clock)}, routes: func(a *app.App) {
		a.WithAuth().HTTP("GET /via").Command(func(ctx context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
			via = append(via, auth.ViaRemember(ctx))
			return core.NoOutput{}, nil
		})
	}})
	updated := e.reload(e.ana).UpdatedAt
	clock.Travel(time.Hour)
	b := e.browser().login(true)
	c := b.jar[rememberCookie]
	if c == nil || c.MaxAge != 400*24*3600 || !c.HttpOnly || !c.Secure || c.SameSite != http.SameSiteLaxMode || c.Path != "/" {
		t.Fatalf("cookie = %v", c)
	}
	if fresh := e.reload(e.ana); fresh.AuthRememberToken() == "" || !fresh.UpdatedAt.Equal(updated) {
		t.Errorf("user = %+v", fresh)
	}

	clock.Travel(30 * 24 * time.Hour) // the session ended long ago
	b.send("GET /via").OK()
	b.send("GET /via").OK()
	if !slices.Equal(via, []bool{true, false}) {
		t.Errorf("ViaRemember = %v", via)
	}

	// A changed cookie, or another one the app encrypted, is a guest's.
	broken := *c
	changed := []byte(c.Value)
	if mid := len(changed) / 2; changed[mid] == 'x' {
		changed[mid] = 'y'
	} else {
		changed[mid] = 'x'
	}
	broken.Value = string(changed)
	e.HTTP("GET /me", origotest.Cookie(&broken)).Status(401)
	broken.Value = "AAAA"
	e.HTTP("GET /me", origotest.Cookie(&broken)).Status(401)

	clock.Travel(370 * 24 * time.Hour) // the cookie carries its own expiry
	r := e.HTTP("GET /me", origotest.Cookie(c)).Status(401)
	if got := r.Headers.Get("Set-Cookie"); !strings.HasPrefix(got, "remember_web=;") || !strings.Contains(got, "Max-Age=0") {
		t.Errorf("Set-Cookie = %q", got)
	}
}

// forgetSession leaves a browser with its remember cookie only.
func (b *browser) forgetSession() *browser {
	delete(b.jar, sessionCookie)
	return b
}

func TestLogoutEndsRememberCookiesEverywhere(t *testing.T) {
	e := start(t, setup{})
	laptop, phone := e.browser().login(true), e.browser().login(true)
	laptop.send("POST /logout").OK()
	if len(laptop.jar) != 0 {
		t.Errorf("cookies after the logout: %v", laptop.jar)
	}
	phone.send("GET /me").OK() // its session goes on, as in Laravel
	phone.forgetSession().send("GET /me").Status(401)
	if phone.has(rememberCookie) {
		t.Error("the dead cookie was not removed")
	}
}

func TestLogoutCurrentDevice(t *testing.T) {
	e := start(t, setup{})
	laptop, phone := e.browser().login(true), e.browser().login(true)
	laptop.send("POST /logout-device").OK()
	if len(laptop.jar) != 0 {
		t.Errorf("cookies after the logout: %v", laptop.jar)
	}
	phone.forgetSession().send("GET /me").OK()
}

func TestUpdatePasswordEndsOtherSessions(t *testing.T) {
	e := start(t, setup{})
	laptop, phone, tablet := e.browser().login(true), e.browser().login(false), e.browser().login(true)
	const next = "battery staple"
	laptop.post("PUT /password", users.UpdatePasswordInput{CurrentPassword: "wrong", Password: next}).
		Status(400).Code("invalid_input").Field("current_password", "The password is incorrect.")
	phone.send("GET /me").OK()
	e.HTTP("PUT /password", origotest.JSON(users.UpdatePasswordInput{CurrentPassword: password, Password: next})).Status(401)

	laptop.post("PUT /password", users.UpdatePasswordInput{CurrentPassword: password, Password: next}).OK()
	laptop.send("GET /me").OK()
	phone.send("GET /me").Status(401)
	tablet.send("GET /me").Status(401)
	tablet.send("GET /me").Status(401)
	tablet.forgetSession().send("GET /me").Status(401)
	if tablet.has(rememberCookie) {
		t.Error("the dead remember cookie was not removed")
	}
	laptop.forgetSession().send("GET /me").OK() // it got a new remember cookie
	laptop.post("POST /login", users.LoginInput{Email: "ana@example.com", Password: next}).OK()

	// The same password ends the other devices too.
	phone.post("POST /login", users.LoginInput{Email: "ana@example.com", Password: next}).OK()
	laptop.post("PUT /password", users.UpdatePasswordInput{CurrentPassword: next, Password: next}).OK()
	phone.send("GET /me").Status(401)
}

func TestLogoutOtherDevices(t *testing.T) {
	e := start(t, setup{configure: databaseSessions})
	e.db(sessiondb.CreateTable)
	laptop, phone, tablet := e.browser().login(true), e.browser().login(false), e.browser().login(true)
	old := e.reload(e.ana).Password
	e.HTTP("POST /logout-others", origotest.JSON(users.LogoutOthersInput{Password: password})).Status(401)
	laptop.post("POST /logout-others", users.LogoutOthersInput{Password: "wrong"}).
		Status(422).Code("invalid_input").Field("password", "The provided password is incorrect.")
	phone.send("GET /me").OK()

	laptop.post("POST /logout-others", users.LogoutOthersInput{Password: password}).OK()
	laptop.send("GET /me").OK()
	phone.send("GET /me").Status(401)
	tablet.send("GET /me").Status(401)
	tablet.forgetSession().send("GET /me").Status(401)
	laptop.forgetSession().send("GET /me").OK() // it got a new remember cookie
	if e.reload(e.ana).Password == old {
		t.Error("the hash is the same")
	}
	phone.login(false) // the password is still the same
	// A user of a request guard has no session.
	e.HTTP("POST /logout-others", token(anaToken), origotest.JSON(users.LogoutOthersInput{Password: password})).Status(500)
}

func TestRememberNeedsAKey(t *testing.T) {
	e := start(t, setup{noKey: true})
	e.browser().login(false).send("GET /me").OK()
	b := e.browser()
	b.post("POST /login", users.LoginInput{Email: "ana@example.com", Password: password, Remember: true}).Status(500)
	// The failed login changed nothing.
	b.send("GET /me").Status(401)
	if got := e.reload(e.ana).AuthRememberToken(); len(b.jar) != 0 || got != "" {
		t.Errorf("cookies %v, remember token %q", b.jar, got)
	}
}

func TestGuestCommands(t *testing.T) {
	e := start(t, setup{})
	ana := e.browser().login(false)
	hidden, missing := e.HTTP("GET /posts/1").Status(404), e.HTTP("GET /posts/99").Status(404)
	if string(hidden.Body) != string(missing.Body) {
		t.Errorf("the draft shows: %s / %s", hidden.Body, missing.Body)
	}
	ana.send("GET /posts/1").OK().JSON("can_update", true).JSON("viewer", "1")
	e.db(func(ctx context.Context) error {
		p := models.Post{UserID: e.ana.ID, Title: "Public"}
		return model.Create(ctx, &p)
	})
	e.HTTP("GET /posts/2").OK().JSON("can_update", false).JSON("viewer", "")
	// As in Laravel, a bad token where guests may come is a guest's.
	e.HTTP("GET /posts/2", token("bad")).OK().JSON("viewer", "")
	e.HTTP("GET /posts/2", token(anaToken)).OK().JSON("viewer", "1")
}

func TestTokenGuard(t *testing.T) {
	e := start(t, setup{})
	e.HTTP("GET /me").Status(401)
	e.HTTP("GET /me", token("bad")).Status(401)
	e.HTTP("GET /me", token(anaToken)).OK().JSON("name", "Ana")
	e.MCP("me", nil, token(anaToken)).OK().JSON("name", "Ana")
	e.CLI("me", "--token", anaToken).OK().JSON("name", "Ana")

	// OrSession: the token first, then the session.
	bob := e.browser()
	bob.post("POST /login", users.LoginInput{Email: "bob@example.com", Password: password}).OK()
	bob.send("GET /me").OK().JSON("name", "Bob")
	bob.send("GET /me", token("bad")).OK().JSON("name", "Bob")
	bob.send("GET /me", token(anaToken)).OK().JSON("name", "Ana")
	// A user the guard found has no session to log out of.
	bob.send("POST /logout", token(anaToken)).Status(500)
	bob.send("POST /logout").OK()

	srv := httptest.NewServer(handler(t, e.app))
	defer srv.Close()
	if got := dial(t, srv, "Authorization: Bearer "+anaToken).call(t, "me", `{}`); !strings.Contains(got, `"name":"Ana"`) {
		t.Errorf("me = %s", got)
	}
	for _, header := range []string{"X-None: 1", "Authorization: Bearer bad"} {
		if got := dial(t, srv, header).call(t, "me", `{}`); !strings.Contains(got, `"unauthenticated"`) {
			t.Errorf("me with %q = %s", header, got)
		}
	}
}

func TestSessionOnWebSocket(t *testing.T) {
	e := start(t, setup{})
	b := e.browser().login(true)
	srv := httptest.NewServer(handler(t, e.app))
	defer srv.Close()
	conn := dial(t, srv, "Cookie: "+sessionCookie+"="+b.jar[sessionCookie].Value+"; "+rememberCookie+"="+b.jar[rememberCookie].Value)
	if got := conn.call(t, "me", `{}`); !strings.Contains(got, `"name":"Ana"`) {
		t.Fatalf("me = %s", got)
	}
	// The session is read-only there.
	for method, input := range map[string]string{"logout": `{}`, "login": `{"email":"ana@example.com","password":"correct horse"}`} {
		if got := conn.call(t, method, input); !strings.Contains(got, `"internal"`) {
			t.Errorf("%s = %s", method, got)
		}
	}
	// A logout of this device closes the open connection, whatever the handshake sent.
	cookies := "Cookie: " + sessionCookie + "=" + b.jar[sessionCookie].Value + "; " + rememberCookie + "=" + b.jar[rememberCookie].Value
	b.send("POST /logout-device").OK()
	conn.expectRevoked(t)
	if got := dial(t, srv, cookies).call(t, "me", `{}`); !strings.Contains(got, `"unauthenticated"`) {
		t.Errorf("me after the logout = %s", got)
	}

	// So does a new login of this browser, but not that of another device.
	b, other := e.browser().login(false), e.browser().login(false)
	mine, theirs := b.dial(srv), other.dial(srv)
	b.login(false)
	mine.expectRevoked(t)
	if got := theirs.call(t, "me", `{}`); !strings.Contains(got, `"name":"Ana"`) {
		t.Errorf("me of the other device = %s", got)
	}
}

func TestOnlyRequestGuards(t *testing.T) {
	type key struct {
		Value string `http:"header=X-Key"`
	}
	ran := 0
	e := start(t, setup{configure: func(_ *origo.Config, c *auth.Config) {
		c.Guard = auth.Via(apitokens.User).Or(func(ctx context.Context, in key) (*models.User, error) {
			ran++
			switch in.Value {
			case "bob":
				user, err := model.Find[models.User](ctx, 2)
				return auth.Found(&user, err)
			case "broken":
				return nil, errors.New("the key server is down")
			}
			return nil, nil
		})
	}, routes: func(a *app.App) {
		a.Public().HTTP("GET /user").Command(func(ctx context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
			auth.User[models.User](ctx)
			return core.NoOutput{}, nil
		})
	}})
	e.HTTP("GET /me", token(anaToken), origotest.Header("X-Key", "bob")).OK().JSON("name", "Ana")
	if ran != 0 {
		t.Error("the second guard ran after the first found the user")
	}
	e.HTTP("GET /me", origotest.Header("X-Key", "bob")).OK().JSON("name", "Bob")
	e.HTTP("GET /me").Status(401)
	e.HTTP("GET /posts/1", origotest.Header("X-Key", "broken")).Status(500)
	// Nothing authenticates a Public command here, and there is no session to log in to.
	e.HTTP("GET /user").Status(500)
	e.HTTP("POST /login", origotest.JSON(users.LoginInput{Email: "ana@example.com", Password: password})).Status(500)
}

func TestPolicies(t *testing.T) {
	e := start(t, setup{routes: func(a *app.App) {
		a.HTTP("GET /denied").Command(func(_ context.Context, _ viewer) (core.NoOutput, core.NoErrors) {
			return core.NoOutput{}, &auth.Denial{Status: 200, Message: "secret"}
		})
		a.Public().HTTP("GET /deny/{status}").CLI("deny").Command(func(_ context.Context, in struct {
			Status int `json:"status"`
		}) (core.NoOutput, core.NoErrors) {
			return core.NoOutput{}, auth.DenyWithStatus(in.Status)
		})
	}})
	ana, bob := authtest.ActingAs(t.Context(), &e.ana), authtest.ActingAs(t.Context(), &e.bob)
	rename := origotest.JSON(map[string]any{"title": "New"})
	e.HTTP("PATCH /posts/1", rename).Status(401)
	e.HTTP("PATCH /posts/1", rename, ana).OK().JSON("title", "New")
	r := e.HTTP("PATCH /posts/1", rename, bob).Status(403).Code("forbidden")
	if r.Err.Message != "You do not own this post." {
		t.Errorf("message = %q", r.Err.Message)
	}
	e.MCP("posts_rename", map[string]any{"id": 1, "title": "x"}, bob).Category(core.CategoryInvalid) // MCP sends only the message
	e.HTTP("PATCH /posts/99", rename, bob).Status(404).Code("not_found")
	e.HTTP("GET /deny/402").Status(402).Code("payment_required")
	e.CLI("deny", "402").Category(core.CategoryForbidden)
	for status, code := range map[int]string{419: "forbidden", 503: "service_unavailable", 599: "forbidden"} {
		if r := e.HTTP(fmt.Sprintf("GET /deny/%d", status)).Status(status).Code(code); r.Err.Message == "" {
			t.Errorf("%d has no message: %s", status, r.Body)
		}
	}
	// As in Laravel, a status that is not an error's is a mistake of the app.
	if r := e.HTTP("GET /denied").Status(500).Code("internal"); strings.Contains(string(r.Body), "secret") {
		t.Errorf("body = %s", r.Body)
	}

	if got := auth.DenyWithStatus(419).Error(); got != "Forbidden" {
		t.Errorf("419 = %q", got)
	}

	ctx := t.Context()
	boom := errors.New("boom")
	var ability auth.Ability[models.User] = func(_ context.Context, u *models.User) error { return auth.Allow(u.Name == "Ana") }
	fails := auth.Ability[models.User](func(context.Context, *models.User) error { return boom })
	if err := auth.AuthorizeFor(ctx, nil, ability); err == nil || err.Error() != "This action is unauthorized." {
		t.Errorf("guest = %v", err)
	}
	if ok, err := auth.Allows(ctx, &e.ana, ability); !ok || err != nil {
		t.Errorf("Ana = %v, %v", ok, err)
	}
	if ok, err := auth.Can(auth.WithUser(ctx, &e.bob), ability); ok || err != nil {
		t.Errorf("Bob = %v, %v", ok, err)
	}
	if ok, err := auth.Can(auth.WithUser(ctx, &e.bob), fails); ok || !errors.Is(err, boom) {
		t.Errorf("failure = %v, %v", ok, err)
	}
}

func TestDatabaseErrorIsNeverAGuest(t *testing.T) {
	e := start(t, setup{})
	in, remembered := e.browser().login(false), e.browser().login(true).forgetSession()
	srv := httptest.NewServer(handler(t, e.app))
	defer srv.Close()
	conn := dial(t, srv, "Cookie: "+sessionCookie+"="+in.jar[sessionCookie].Value)
	e.breakUsers()
	for _, target := range []string{"GET /me", "GET /posts/1"} {
		in.send(target).Status(500).Code("internal")
		remembered.send(target).Status(500)
		e.HTTP(target, token(anaToken)).Status(500)
	}
	if !remembered.has(rememberCookie) {
		t.Error("a database error removed the remember cookie")
	}
	if got := conn.call(t, "posts.get", `{"id":1}`); !strings.Contains(got, `"internal"`) {
		t.Errorf("ws = %s", got)
	}
	e.browser().post("POST /login", users.LoginInput{Email: "ana@example.com", Password: password}).Status(500)
}

type name struct {
	Name string `json:"name"`
}

func TestNestedCallsSeeTheSameUser(t *testing.T) {
	var renameCmd *core.Command[posts.RenameInput, models.Post]
	var me *core.Command[users.MeInput, models.User]
	var inner http.Handler
	e := start(t, setup{routes: func(a *app.App) {
		renameCmd = a.WithAuth().Command(posts.Rename)
		me = a.Command(users.Me)
		a.WithAuth().HTTP("POST /nested").Command(func(ctx context.Context, _ core.NoInput) (models.Post, core.NoErrors) {
			p, err := renameCmd.Call(ctx, posts.RenameInput{ID: 1, Title: "nested"})
			return p, err
		})
		// Also right after a login in the same call.
		a.Public().HTTP("POST /login-me").Command(func(ctx context.Context, in users.LoginInput) (models.User, core.NoErrors) {
			if err := auth.Attempt(ctx, in.Email, in.Password, in.Remember); err != nil {
				return models.User{}, err
			}
			u, err := me.Call(ctx, users.MeInput{})
			return u, err
		})
		// A request the command makes to its own app is not its caller's.
		a.WithAuth().HTTP("GET /inprocess").Command(func(ctx context.Context, _ core.NoInput) (name, core.NoErrors) {
			w := httptest.NewRecorder()
			inner.ServeHTTP(w, httptest.NewRequestWithContext(ctx, "GET", "/me", http.NoBody))
			return name{http.StatusText(w.Code)}, nil
		})
		// A cron job has no user until it says whose work it does.
		a.CRON("@daily").CLI("nightly").Command(func(ctx context.Context, _ core.NoInput) (name, core.NoErrors) {
			if auth.ID(ctx) != "" {
				t.Error("a cron job has a user")
			}
			if _, err := me.Call(ctx, users.MeInput{}); !errors.Is(err, auth.Unauthenticated{}) {
				t.Errorf("a call without a user = %v", err)
			}
			p, err := renameCmd.Call(auth.WithUser(ctx, &e2eUser), posts.RenameInput{ID: 1, Title: "by cron"})
			return name{p.Title}, err
		})
	}, options: []origotest.Option{origotest.WithConfig(func(c *origo.Config) { c.Channels = append(c.Channels, cron.New(cron.Config{})) })}})
	e2eUser = e.ana
	inner = handler(t, e.app)
	ana := e.browser().login(false)
	e.d.Reset()
	ana.send("POST /nested").OK().JSON("title", "nested")
	lookups := 0
	for _, s := range e.d.Stats().Statements {
		if strings.Contains(s, `FROM "users"`) {
			lookups++
		}
	}
	if lookups != 1 {
		t.Errorf("%d user lookups: %q", lookups, e.d.Stats().Statements)
	}
	e.browser().post("POST /login-me", users.LoginInput{Email: "bob@example.com", Password: password}).OK().JSON("name", "Bob")
	e.HTTP("GET /inprocess", token(anaToken)).OK().JSON("name", "Unauthorized")
	e.CLI("nightly").OK().JSON("name", "by cron")
}

var e2eUser models.User

func TestActingAs(t *testing.T) {
	e := start(t, setup{})
	e.HTTP("GET /me", authtest.ActingAs(t.Context(), &e.ana)).OK().JSON("name", "Ana")
	e.HTTP("GET /me", authtest.ActingAs(t.Context(), &e.bob), token(anaToken)).OK().JSON("name", "Bob")
	e.HTTP("GET /me", authtest.ActingAs[models.User](t.Context(), nil)).Status(401)
	e.MCP("me", nil, authtest.ActingAs(t.Context(), &e.bob)).OK().JSON("name", "Bob")
	// The session still works for a user it did not log in.
	e.HTTP("POST /logout", authtest.ActingAs(t.Context(), &e.ana)).OK()
}

func TestValidateAndRehash(t *testing.T) {
	e := start(t, setup{})
	e.db(func(ctx context.Context) error {
		for pw, want := range map[string]bool{password: true, "wrong": false, "": false} {
			u, err := auth.Validate[models.User](ctx, "ana@example.com", pw)
			if err != nil || (u != nil) != want {
				t.Errorf("Validate(%q) = %v, %v", pw, u, err)
			}
		}
		// A user without a password, and one whose hash can't be read, never match.
		for _, h := range []string{"", "nonsense"} {
			if err := model.Update(ctx, &e.bob, db.Values{"password": h}); err != nil {
				return err
			}
			if u, err := auth.Validate[models.User](ctx, "bob@example.com", ""); u != nil || err != nil {
				t.Errorf("hash %q: %v, %v", h, u, err)
			}
		}
		return nil
	})
	const old = "$2a$05$" // cost 5, where the configuration says 4
	e.db(func(ctx context.Context) error {
		h, err := oldHash()
		if err != nil {
			return err
		}
		return model.Update(ctx, &e.ana, db.Values{"password": h})
	})
	if !strings.HasPrefix(e.reload(e.ana).Password, old) {
		t.Fatal("the fixture is not an old hash")
	}
	e.db(func(ctx context.Context) error {
		if u, err := auth.Validate[models.User](ctx, "ana@example.com", password); u == nil || err != nil {
			t.Errorf("Validate with an old hash = %v, %v", u, err)
		}
		return nil
	})
	if !strings.HasPrefix(e.reload(e.ana).Password, old) {
		t.Error("Validate changed the hash, which ends the user's sessions")
	}
	b := e.browser().login(true)
	if got := e.reload(e.ana).Password; strings.HasPrefix(got, old) {
		t.Errorf("the hash was not renewed: %s", got)
	}
	b.send("GET /me").OK()
	b.forgetSession().send("GET /me").OK()
}

func TestRegister(t *testing.T) {
	seen := ""
	e := start(t, setup{routes: func(a *app.App) {
		a.ON(auth.Event[auth.Registered[models.User]]()).Command(func(_ context.Context, ev auth.Registered[models.User]) (core.NoOutput, core.NoErrors) {
			seen = ev.User.Name
			return core.NoOutput{}, nil
		})
	}})
	b := e.browser()
	in := users.RegisterInput{Name: "Cleo", Email: "cleo@example.com", Password: password}
	b.post("POST /register", in).OK()
	b.send("GET /me").OK().JSON("name", "Cleo")
	b.post("POST /register", in).Status(409).Code("email_taken")
	if seen != "Cleo" {
		t.Errorf("the listener saw %q", seen)
	}
}

// activeUsers leaves Bob out, as an app does with suspended users.
type activeUsers struct{ auth.ModelUsers[models.User] }

func (a activeUsers) Find(ctx context.Context, id string) (*models.User, error) {
	u, err := a.ModelUsers.Find(ctx, id)
	if err != nil || u == nil || u.Name == "Bob" {
		return nil, err
	}
	return u, nil
}

func TestOwnUsersUsernameAndRememberFor(t *testing.T) {
	e := start(t, setup{configure: func(_ *origo.Config, c *auth.Config) {
		c.Users = activeUsers{auth.ModelUsers[models.User]{Username: "name"}}
		c.Username = "name"
		c.RememberFor = 24 * time.Hour
	}, routes: func(a *app.App) {
		a.Public().HTTP("POST /by-name").Command(func(ctx context.Context, in struct {
			Name string `json:"name"`
		}) (core.NoOutput, core.NoErrors) {
			err := auth.Attempt(ctx, in.Name, password, true)
			return core.NoOutput{}, err
		})
	}})
	ana, bob := e.browser(), e.browser()
	ana.post("POST /by-name", name{"Ana"}).OK()
	ana.send("GET /me").OK()
	if got := ana.jar[rememberCookie].MaxAge; got != 24*3600 {
		t.Errorf("Max-Age = %d", got)
	}
	ana.post("POST /by-name", name{"ana@example.com"}).Status(422).Field("name", failed)
	bob.post("POST /by-name", name{"Bob"}).OK()
	bob.send("GET /me").Status(401) // logged out on the next request
}

// missingUsers says that nobody matches in one of the ways a finder may.
type missingUsers struct {
	auth.ModelUsers[models.User]
	missing func(user *models.User) (*models.User, error)
}

func (m missingUsers) turnAway(user *models.User, err error) (*models.User, error) {
	if err == nil && (user == nil || user.Name == "Bob") {
		return m.missing(user)
	}
	return user, err
}

func (m missingUsers) Find(ctx context.Context, id string) (*models.User, error) {
	return m.turnAway(m.ModelUsers.Find(ctx, id))
}

func (m missingUsers) FindForLogin(ctx context.Context, login string) (*models.User, error) {
	if login == "bob" { // found here, so that only Find turns Bob away
		return m.ModelUsers.FindForLogin(ctx, "bob@example.com")
	}
	return m.turnAway(m.ModelUsers.FindForLogin(ctx, login))
}

func TestFindersReportNoUser(t *testing.T) {
	type key struct {
		Value string `http:"header=X-Key"`
	}
	for label, tc := range map[string]struct {
		missing func(*models.User) (*models.User, error)
		status  int
		session int // of a request of Bob, logged in
	}{
		"ErrUserNotFound": {func(u *models.User) (*models.User, error) {
			return u, fmt.Errorf("suspended: %w", auth.ErrUserNotFound)
		}, 422, 401},
		"ErrNotFound":   {func(u *models.User) (*models.User, error) { return u, fmt.Errorf("no row: %w", db.ErrNotFound) }, 422, 401},
		"nil":           {func(*models.User) (*models.User, error) { return nil, nil }, 422, 401},
		"another error": {func(u *models.User) (*models.User, error) { return u, errors.New("down") }, 500, 500},
	} {
		t.Run(label, func(t *testing.T) {
			e := start(t, setup{configure: func(_ *origo.Config, c *auth.Config) {
				c.Users = missingUsers{missing: tc.missing}
				c.Guard = auth.Via(func(_ context.Context, in key) (*models.User, error) {
					if in.Value == "" {
						return nil, auth.ErrUserNotFound
					}
					return tc.missing(&models.User{ID: 1, Name: "Ana"})
				}).OrSession()
			}})
			for _, login := range []string{"bob@example.com", "nobody@example.com"} {
				e.HTTP("POST /login", origotest.JSON(users.LoginInput{Email: login, Password: password})).Status(tc.status)
			}
			e.HTTP("GET /me", origotest.Header("X-Key", "x")).Status(tc.session)
			for _, forget := range []bool{false, true} { // with the session, and with the remember cookie
				b := e.browser()
				b.post("POST /login", users.LoginInput{Email: "bob", Password: password, Remember: true}).OK()
				if forget {
					b.forgetSession()
				}
				b.send("GET /me").Status(tc.session)
				if forget && b.has(rememberCookie) != (tc.session == 500) {
					t.Errorf("cookies = %v", b.jar)
				}
			}
			e.browser().login(true).send("GET /me").OK()
		})
	}
}

func TestEvents(t *testing.T) {
	var got []string
	note := func(s string, args ...any) (core.NoOutput, core.NoErrors) {
		got = append(got, fmt.Sprintf(s, args...))
		return core.NoOutput{}, nil
	}
	e := start(t, setup{routes: func(a *app.App) {
		a.ON(auth.Event[auth.LoginThrottled]()).Command(func(_ context.Context, ev auth.LoginThrottled) (core.NoOutput, core.NoErrors) {
			return note("throttled %s %s %s", ev.Login, ev.IP, ev.RetryAfter)
		})
		a.ON(auth.Event[auth.AttemptingLogin]()).Command(func(_ context.Context, ev auth.AttemptingLogin) (core.NoOutput, core.NoErrors) {
			return note("attempting %s %v", ev.Login, ev.Remember)
		})
		a.ON(auth.Event[auth.CredentialsValidated[models.User]]()).Command(func(_ context.Context, ev auth.CredentialsValidated[models.User]) (core.NoOutput, core.NoErrors) {
			return note("validated %s", ev.User.Name)
		})
		a.ON(auth.Event[auth.LoginFailed[models.User]]()).Command(func(_ context.Context, ev auth.LoginFailed[models.User]) (core.NoOutput, core.NoErrors) {
			return note("failed %s %v", ev.Login, ev.User != nil)
		})
		// A listener sees the user who did it, and its error does not stop the login.
		a.ON(auth.Event[auth.LoggedIn[models.User]]()).Command(func(ctx context.Context, ev auth.LoggedIn[models.User]) (core.NoOutput, core.NoErrors) {
			_, _ = note("in %s %v %s", ev.User.Name, ev.Remember, auth.User[models.User](ctx).Name)
			return core.NoOutput{}, errors.New("the listener failed")
		})
		a.ON(auth.Event[auth.UserAuthenticated[models.User]]()).Command(func(_ context.Context, ev auth.UserAuthenticated[models.User]) (core.NoOutput, core.NoErrors) {
			return note("authenticated %s", ev.User.Name)
		})
		a.ON(auth.Event[auth.LoggedOut[models.User]]()).Command(func(_ context.Context, ev auth.LoggedOut[models.User]) (core.NoOutput, core.NoErrors) {
			return note("out %s", ev.User.Name)
		})
		a.ON(auth.Event[auth.CurrentDeviceLoggedOut[models.User]]()).Command(func(_ context.Context, ev auth.CurrentDeviceLoggedOut[models.User]) (core.NoOutput, core.NoErrors) {
			return note("device out %s", ev.User.Name)
		})
		a.ON(auth.Event[auth.OtherDevicesLoggedOut[models.User]]()).Command(func(_ context.Context, ev auth.OtherDevicesLoggedOut[models.User]) (core.NoOutput, core.NoErrors) {
			return note("others out %s", ev.User.Name)
		})
		a.Public().HTTP("POST /once").Command(func(ctx context.Context, in users.LoginInput) (core.NoOutput, core.NoErrors) {
			err := auth.AttemptThrottled(ctx, in.Email, in.Password, in.Remember, cache.Limit{Max: 1, Per: time.Minute})
			return core.NoOutput{}, err
		})
	}})
	want := func(events ...string) {
		t.Helper()
		if !slices.Equal(got, events) {
			t.Errorf("events = %q, want %q", got, events)
		}
		got = nil
	}
	b, other := e.browser(), e.browser()
	b.login(true)
	want("attempting ana@example.com true", "validated Ana", "in Ana true Ana", "authenticated Ana")
	b.send("GET /me").OK()
	want("authenticated Ana")
	b.forgetSession().send("GET /me").OK()
	want("in Ana true Ana")
	other.login(false)
	got = nil
	b.post("PUT /password", users.UpdatePasswordInput{CurrentPassword: password, Password: password}).OK()
	want("authenticated Ana", "others out Ana")
	other.send("GET /me").Status(401)
	want("device out Ana")
	other.login(false)
	got = nil
	other.post("POST /logout-others", users.LogoutOthersInput{Password: "wrong"}).Status(422)
	want("authenticated Ana")
	other.post("POST /logout-others", users.LogoutOthersInput{Password: password}).OK()
	want("authenticated Ana", "others out Ana")
	b.send("GET /me").Status(401)
	want("device out Ana")
	b.login(true)
	got = nil
	b.send("POST /logout-device").OK()
	want("authenticated Ana", "device out Ana")
	b.login(false)
	got = nil
	b.send("POST /logout").OK()
	want("authenticated Ana", "out Ana")
	b.post("POST /once", users.LoginInput{Email: "ana@example.com", Password: "no"}).Status(422)
	want("attempting ana@example.com false", "failed ana@example.com true")
	b.post("POST /once", users.LoginInput{Email: "ana@example.com", Password: "no"}).Status(429)
	want("throttled ana@example.com 192.0.2.1 1m0s")
}

func TestCrossOriginRememberCookie(t *testing.T) {
	e := start(t, setup{})
	c := e.browser().login(true).jar[rememberCookie]
	// Another site can't act as the user, even when the browser sends the cookie.
	e.HTTP("POST /posts", origotest.JSON(posts.CreateInput{Title: "x"}), origotest.Cookie(c),
		origotest.Header("Sec-Fetch-Site", "cross-site"), origotest.Header("Origin", "https://evil.example")).Status(401)
}

func TestSessionOfAnotherKind(t *testing.T) {
	// A session.SetUser of the app itself has no fingerprint, so it logs nobody in.
	e := start(t, setup{routes: func(a *app.App) {
		a.Public().HTTP("POST /raw").Command(func(ctx context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
			err := session.SetUser(ctx, "1")
			return core.NoOutput{}, err
		})
	}})
	b := e.browser()
	b.send("POST /raw").OK()
	b.send("GET /me").Status(401)
}

func TestForgottenCommandDoesNotStart(t *testing.T) {
	ok := func(context.Context, core.NoInput) (core.NoOutput, core.NoErrors) { return core.NoOutput{}, nil }
	for label, tc := range map[string]struct {
		setup setup
		want  string
	}{
		"http": {setup{routes: func(a *app.App) { a.HTTP("GET /x").Command(ok) }}, "clients reach this command on http: take the user"},
		"ws":   {setup{routes: func(a *app.App) { a.CLI("x").WS("x").Command(ok) }}, "clients reach this command on ws"},
		"mcp":  {setup{routes: func(a *app.App) { a.MCP("x").Command(ok) }}, "clients reach this command on mcp"},
		"topic": {setup{routes: func(a *app.App) {
			a.WS("news").Subscribe(core.Event[string]("news"), ok)
		}}, "clients reach this command on ws"},
		"user from the client": {setup{routes: func(a *app.App) {
			a.Public().HTTP("POST /x").Command(func(context.Context, struct {
				User models.User `json:"user"`
			}) (core.NoOutput, core.NoErrors) {
				return core.NoOutput{}, nil
			})
		}}, "only a resolver can give it"},
		"only middleware takes the user": {setup{routes: func(a *app.App) {
			audit := func(ctx context.Context, _ viewer, next core.Next) core.NoErrors {
				err := next(ctx)
				return err
			}
			a.With(audit).HTTP("DELETE /everything").Command(ok)
		}}, "clients reach this command on http"},
		"only a resolver takes the user": {setup{routes: func(a *app.App) {
			a.Resolver("locale", func(context.Context, viewer) (string, core.NoErrors) { return "en", nil })
			a.HTTP("DELETE /everything").Command(func(context.Context, struct {
				Locale string `ext:"locale"`
			}) (core.NoOutput, core.NoErrors) {
				return core.NoOutput{}, nil
			})
		}}, "clients reach this command on http"},
		"wrong Users": {setup{configure: func(_ *origo.Config, c *auth.Config) { c.Users = 1 }}, "auth.Config.Users is a int, which is not an auth.Users[models.User]"},
		"five guards": {setup{configure: func(_ *origo.Config, c *auth.Config) {
			c.Guard = auth.Via(apitokens.User).Or(apitokens.User).Or(apitokens.User).Or(apitokens.User).Or(apitokens.User)
		}}, "use at most 4"},
	} {
		t.Run(label, func(t *testing.T) {
			o := options(tc.setup)
			o.Register = tc.setup.routes
			_, err := origo.New(o)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("err = %v", err)
			}
		})
	}
	// On the CLI alone nobody has to say anything, and an embedded input counts.
	o := options(setup{})
	o.Register = func(a *app.App) {
		a.CLI("x").Command(ok)
		a.HTTP("GET /x").Command(func(context.Context, struct{ Viewer }) (core.NoOutput, core.NoErrors) { return core.NoOutput{}, nil })
	}
	if _, err := origo.New(o); err != nil {
		t.Error(err)
	}
}
