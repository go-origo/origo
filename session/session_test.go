package session_test

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"maps"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/cli"
	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/channel"
	"github.com/go-origo/origo/mcp"
	"github.com/go-origo/origo/session"
	"github.com/go-origo/origo/session/sessiontest"
	origotest "github.com/go-origo/origo/testing"
	"github.com/go-origo/origo/web"
)

const (
	key1 = "AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8="
	key2 = "ICEiIyQlJicoKSorLC0uLzAxMjM0NTY3ODk6Ozw9Pj8="
)

// step is what the command of a test app runs; its result is the response.
type step = func(context.Context) (any, error)

// testApp is an app whose "POST /" command runs the step set last.
type testApp struct {
	*origotest.Client
	step  step
	clock *origotest.Clock
	cfg   session.Config // filled by Configure
}

type out struct{ V any }

var errFailed = errors.New("failed")

func newApp(t *testing.T, env map[string]string, configure func(*session.Config)) *testApp {
	t.Helper()
	a := &testApp{clock: origotest.FreezeTime(time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC))}
	a.Client = origotest.New(t, origo.Options[core.App]{
		Env:    origo.NewEnv(env),
		Config: origo.Config{Channels: []core.Channel{web.New(web.Config{}), cli.New(cli.Config{}), mcp.New(mcp.Config{Path: "/mcp"})}},
		Configure: func(cfg *origo.Config, _ *origo.Env) {
			c := origo.Section[session.Config](cfg)
			if configure != nil {
				configure(c)
			}
			a.cfg = *c
		},
		Register: func(app *core.App) {
			run := func(ctx context.Context, _ core.NoInput) (out, core.NoErrors) {
				v, err := a.step(ctx)
				if err != nil {
					t.Error(err)
				}
				return out{v}, nil
			}
			app.HTTP("POST /").CLI("run").MCP("run").Doc(core.Doc{Summary: "runs the step"}).Command(run)
			app.HTTP("POST /ignores").Command(func(context.Context, core.NoInput) (core.NoOutput, core.NoErrors) { return core.NoOutput{}, nil })
		},
	}, origotest.WithClock(a.clock))
	return a
}

// do runs f in a request of b and returns the response.
func (a *testApp) do(b *sessiontest.Browser, f step) *origotest.Result {
	a.step = f
	return b.HTTP("POST /")
}

// drivers are the built-in ones, by name.
func drivers(t *testing.T) map[string]map[string]string {
	return map[string]map[string]string{
		"memory":    {},
		"encrypted": {"SESSION_ENCRYPT": "true", "SESSION_KEY": key1},
		"file":      {"SESSION_DRIVER": "file", "SESSION_URL": filepath.Join(t.TempDir(), "sessions")},
		"cookie":    {"SESSION_DRIVER": "cookie", "SESSION_KEY": key1},
	}
}

func put(key string, value any) step {
	return func(ctx context.Context) (any, error) { session.Put(ctx, key, value); return nil, nil }
}

func get(key string) step {
	return func(ctx context.Context) (any, error) { return session.ValueOr(ctx, key, "none"), nil }
}

func TestDataSurvivesRequests(t *testing.T) {
	type cart struct {
		Items []string
		Wait  time.Duration
	}
	for name, env := range drivers(t) {
		t.Run(name, func(t *testing.T) {
			a := newApp(t, env, nil)
			b := sessiontest.NewBrowser(a.Client)
			a.do(b, func(ctx context.Context) (any, error) {
				session.Put(ctx, "cart", cart{[]string{"milk"}, time.Minute})
				session.Put(ctx, "gone", 1)
				return session.Increment(ctx, "visits", 2), nil
			}).OK().JSON("V", 2)
			c := b.Cookie("origo_session")
			if c == nil || !c.Secure || !c.HttpOnly || c.SameSite != http.SameSiteLaxMode || c.Path != "/" || c.MaxAge != 7200 {
				t.Fatalf("cookie = %+v", c)
			}
			a.do(b, func(ctx context.Context) (any, error) {
				if v, ok := session.Value[cart](ctx, "cart"); !ok || v.Wait != time.Minute || len(v.Items) != 1 {
					t.Errorf("cart = %+v, %v", v, ok)
				}
				if _, ok := session.Value[int](ctx, "cart"); ok {
					t.Error("a cart decoded into an int")
				}
				if v, ok := session.Pull[int](ctx, "gone"); v != 1 || !ok || session.Has(ctx, "gone") {
					t.Errorf("Pull = %d, %v", v, ok)
				}
				return session.Increment(ctx, "visits", -1), nil
			}).OK().JSON("V", 1)
			a.do(b, func(ctx context.Context) (any, error) { return session.Has(ctx, "gone"), nil }).OK().JSON("V", false)
			// Another browser shares nothing.
			a.do(sessiontest.NewBrowser(a.Client), get("cart")).OK().JSON("V", "none")
		})
	}
}

// A request that stores nothing starts no session, unless the app asks for it.
func TestLazyStart(t *testing.T) {
	a := newApp(t, nil, nil)
	for _, f := range []step{
		get("x"),
		func(ctx context.Context) (any, error) { session.Now(ctx, "x", 1); return nil, nil },
		func(ctx context.Context) (any, error) { session.Put(ctx, "x", 1); session.Flush(ctx); return nil, nil },
		func(ctx context.Context) (any, error) { return nil, session.Invalidate(ctx) },
	} {
		if res := a.do(sessiontest.NewBrowser(a.Client), f).OK(); res.Headers.Get("Set-Cookie") != "" {
			t.Errorf("Set-Cookie = %q", res.Headers.Get("Set-Cookie"))
		}
	}
	a = newApp(t, nil, func(c *session.Config) { c.SaveUninitialized = true })
	if b := sessiontest.NewBrowser(a.Client); b.HTTP("POST /ignores").OK() != nil && b.Cookie("origo_session") == nil {
		t.Error("SaveUninitialized set no cookie")
	}
}

func TestLoginAndLogout(t *testing.T) {
	for name, env := range drivers(t) {
		t.Run(name, func(t *testing.T) {
			a := newApp(t, env, nil)
			b := sessiontest.NewBrowser(a.Client)
			id := func(ctx context.Context) (any, error) { return session.ID(ctx), nil }
			a.do(b, put("theme", "dark")).OK()
			planted := b.Cookie("origo_session")
			var before, after string
			a.do(b, func(ctx context.Context) (any, error) {
				before = session.ID(ctx)
				err := session.SetUser(ctx, "7")
				after = session.ID(ctx)
				return nil, err
			}).OK()
			if before == after || b.Cookie("origo_session").Value == planted.Value {
				t.Error("SetUser kept the ID")
			}
			a.do(b, id).OK().JSON("V", after)
			a.do(b, func(ctx context.Context) (any, error) {
				return session.UserID(ctx) + session.ValueOr(ctx, "theme", ""), nil
			}).OK().JSON("V", "7dark")
			a.step = func(ctx context.Context) (any, error) {
				return session.UserID(ctx) + session.ValueOr(ctx, "theme", ""), nil
			}
			want := "" // the planted session ended with the login
			if name == "cookie" {
				want = "dark" // a copied cookie cannot be revoked, but it knows no user
			}
			a.HTTP("POST /", origotest.Cookie(planted)).OK().JSON("V", want)

			old := b.Cookie("origo_session")
			res := a.do(b, func(ctx context.Context) (any, error) { return nil, session.Invalidate(ctx) }).OK()
			if b.Cookie("origo_session") != nil || !strings.Contains(res.Headers.Get("Set-Cookie"), "Max-Age=0") {
				t.Errorf("the logout left the cookie: %q", res.Headers.Get("Set-Cookie"))
			}
			if name != "cookie" {
				a.step = func(ctx context.Context) (any, error) { return session.UserID(ctx), nil }
				a.HTTP("POST /", origotest.Cookie(old)).OK().JSON("V", "")
			}
			// What is stored after the logout starts a new session.
			a.do(b, func(ctx context.Context) (any, error) {
				err := session.Invalidate(ctx)
				session.Flash(ctx, "status", "bye")
				return nil, err
			}).OK()
			a.do(b, get("status")).OK().JSON("V", "bye")
		})
	}
}

func TestUnknownTokenIsNotAdopted(t *testing.T) {
	a := newApp(t, nil, nil)
	a.step = put("x", 1)
	planted := &http.Cookie{Name: "origo_session", Value: strings.Repeat("A", 43)}
	res := a.HTTP("POST /", origotest.Cookie(planted)).OK()
	if c := res.Headers.Get("Set-Cookie"); c == "" || strings.Contains(c, planted.Value) {
		t.Errorf("Set-Cookie = %q", c)
	}
	for _, v := range []string{"", "x", strings.Repeat("A", 5000), "../../etc/passwd"} {
		a.HTTP("POST /", origotest.Cookie(&http.Cookie{Name: "origo_session", Value: v})).OK()
	}
}

func TestFlash(t *testing.T) {
	for name, env := range drivers(t) {
		t.Run(name, func(t *testing.T) {
			a := newApp(t, env, nil)
			b := sessiontest.NewBrowser(a.Client)
			flash := func(ctx context.Context) (any, error) {
				session.Flash(ctx, "status", "saved")
				session.Flash(ctx, "other", "x")
				return session.ValueOr(ctx, "status", "none"), nil
			}
			a.do(b, flash).OK().JSON("V", "saved")
			b.HTTP("POST /ignores").OK() // consumes nothing
			a.clock.Travel(30 * time.Minute)
			b.HTTP("POST /ignores").OK() // nor does one that extends the session
			a.do(b, get("status")).OK().JSON("V", "saved")
			a.do(b, get("status")).OK().JSON("V", "none")

			a.do(b, flash).OK()
			a.do(b, func(ctx context.Context) (any, error) { session.Keep(ctx, "status"); return nil, nil }).OK()
			a.do(b, func(ctx context.Context) (any, error) {
				if session.Has(ctx, "other") {
					t.Error("Keep kept other")
				}
				session.Reflash(ctx)
				return nil, nil
			}).OK()
			a.do(b, get("status")).OK().JSON("V", "saved")
			a.do(b, get("status")).OK().JSON("V", "none")

			a.do(b, flash).OK()
			a.do(b, put("status", "permanent")).OK()
			a.do(b, get("x")).OK()
			a.do(b, get("status")).OK().JSON("V", "permanent")
			a.do(b, func(ctx context.Context) (any, error) {
				session.Now(ctx, "now", "here")
				return session.ValueOr(ctx, "now", "none"), nil
			}).OK().JSON("V", "here")
			a.do(b, get("now")).OK().JSON("V", "none")
		})
	}
}

func TestLifetimes(t *testing.T) {
	for name, env := range drivers(t) {
		t.Run(name, func(t *testing.T) {
			env["SESSION_LIFETIME"], env["SESSION_ABSOLUTE_LIFETIME"] = "1h", "3h"
			a := newApp(t, env, nil)
			b := sessiontest.NewBrowser(a.Client)
			a.do(b, put("x", "here")).OK()
			a.clock.Travel(time.Minute)
			if res := a.do(b, get("x")).OK(); res.Headers.Get("Set-Cookie") != "" {
				t.Error("a request a minute later wrote the session")
			}
			for range 3 { // activity extends it
				a.clock.Travel(50 * time.Minute)
				a.do(b, get("x")).OK().JSON("V", "here")
			}
			if c := b.Cookie("origo_session"); c.MaxAge != 29*60 {
				t.Errorf("Max-Age = %d near the absolute end, want %d", c.MaxAge, 29*60)
			}
			a.do(b, func(ctx context.Context) (any, error) { return nil, session.Regenerate(ctx) }).OK()
			a.clock.Travel(30 * time.Minute) // 3h01m after it started
			a.do(b, get("x")).OK().JSON("V", "none")

			a.do(b, put("x", "here")).OK()
			a.clock.Travel(time.Hour)
			a.do(b, get("x")).OK().JSON("V", "none")
		})
	}
}

// The absolute lifetime of a login does not count the anonymous session before it.
func TestLoginRestartsTheAbsoluteLifetime(t *testing.T) {
	for name, env := range drivers(t) {
		t.Run(name, func(t *testing.T) {
			env["SESSION_LIFETIME"], env["SESSION_ABSOLUTE_LIFETIME"] = "1h", "3h"
			a := newApp(t, env, nil)
			b := sessiontest.NewBrowser(a.Client)
			wait := func(n int) {
				for range n { // activity extends it
					a.clock.Travel(50 * time.Minute)
					a.do(b, get("x")).OK().JSON("V", "here")
				}
			}
			a.do(b, put("x", "here")).OK()
			wait(3) // 2h30m
			a.do(b, func(ctx context.Context) (any, error) { return nil, session.SetUser(ctx, "7") }).OK()
			wait(3) // 2h30m after the login
			a.do(b, func(ctx context.Context) (any, error) { return nil, session.Regenerate(ctx) }).OK()
			a.clock.Travel(30 * time.Minute)
			a.do(b, get("x")).OK().JSON("V", "none")
		})
	}
}

func TestExpireOnClose(t *testing.T) {
	a := newApp(t, map[string]string{"SESSION_EXPIRE_ON_CLOSE": "true", "SESSION_COOKIE": "sid", "SESSION_ABSOLUTE_LIFETIME": "-1s"}, nil)
	b := sessiontest.NewBrowser(a.Client)
	a.do(b, put("x", 1)).OK()
	if c := b.Cookie("sid"); c == nil || c.MaxAge != 0 || !c.Expires.IsZero() {
		t.Errorf("cookie = %+v", c)
	}
}

// fakeStore fails or runs a hook on demand, over the memory of a map.
type fakeStore struct {
	records                         map[string]session.Record
	failRead, failWrite, failCreate bool
	beforeUpdate                    func()
	creates, updates, deletes       int
}

func (f *fakeStore) Read(ctx context.Context, id string) ([]byte, bool, error) {
	if f.failRead {
		return nil, false, errFailed
	}
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	r, ok := f.records[id]
	return r.Payload, ok, nil
}

func (f *fakeStore) Create(ctx context.Context, id string, r session.Record) error {
	if f.failWrite || f.failCreate {
		return errFailed
	}
	f.creates++
	f.records[id] = r
	return ctx.Err()
}

// userStore is a fakeStore that finds the sessions of a user.
type userStore struct {
	*fakeStore
	fail bool
}

func (s *userStore) DestroyOthers(_ context.Context, userID, except string) error {
	if s.fail {
		return errFailed
	}
	maps.DeleteFunc(s.records, func(id string, r session.Record) bool { return r.UserID == userID && id != except })
	return nil
}

func (f *fakeStore) Update(_ context.Context, id string, r session.Record) (bool, error) {
	if f.beforeUpdate != nil {
		f.beforeUpdate()
	}
	if f.failWrite {
		return false, errFailed
	}
	f.updates++
	if _, ok := f.records[id]; !ok {
		return false, nil
	}
	f.records[id] = r
	return true, nil
}

func (f *fakeStore) Delete(_ context.Context, id string) (bool, error) {
	if f.failWrite {
		return false, errFailed
	}
	f.deletes++
	_, ok := f.records[id]
	delete(f.records, id)
	return ok, nil
}

func newFake(t *testing.T, env map[string]string) (*testApp, *fakeStore) {
	f := &fakeStore{records: map[string]session.Record{}}
	return newApp(t, env, func(c *session.Config) { c.Store = f }), f
}

// quiet drops the log of the failures a test provokes and returns it.
func quiet(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })
	return &buf
}

func TestFailuresAnswer500(t *testing.T) {
	log := quiet(t)
	a, f := newFake(t, nil)
	b := sessiontest.NewBrowser(a.Client)
	failed := func(what string, res *origotest.Result) {
		t.Helper()
		res.Status(500).Code("internal")
		origotest.ReportedAs[error](t, res)
		if ct := res.Headers.Get("Content-Type"); ct != "application/problem+json" || res.Headers.Get("Set-Cookie") != "" || bytes.Contains(res.Body, []byte("secret")) {
			t.Errorf("%s: %v %s", what, res.Headers, res.Body)
		}
	}
	secret := func(ctx context.Context) (any, error) {
		core.SetResponseHeader(ctx, "Set-Cookie", "a=b")
		session.Put(ctx, "x", 1)
		return "secret", nil
	}
	f.failWrite = true
	failed("create", a.do(b, secret))
	f.failWrite = false
	a.do(b, put("x", 1)).OK()
	f.failCreate = true
	failed("rotation", a.do(b, func(ctx context.Context) (any, error) { return nil, session.Regenerate(ctx) }))
	if len(f.records) != 0 {
		t.Error("failed rotation left the old ID valid")
	}
	f.failCreate = false
	a.do(b, put("x", 1)).OK()
	f.failWrite = true
	failed("update", a.do(b, secret))
	failed("delete", a.do(b, func(ctx context.Context) (any, error) { return nil, session.Invalidate(ctx) }))
	f.failWrite, f.failRead = false, true
	ran := false
	failed("read", a.do(b, func(context.Context) (any, error) { ran = true; return nil, nil }))
	if ran {
		t.Error("the command ran without its session")
	}
	f.failRead = false
	failed("encode", a.do(b, put("x", func() {})))
	failed("decrement overflow", a.do(b, func(ctx context.Context) (any, error) { return session.Decrement(ctx, "n", -1<<63), nil }))
	failed("increment", a.do(b, func(ctx context.Context) (any, error) {
		session.Put(ctx, "n", "text")
		return session.Increment(ctx, "n", 1), nil
	}))
	if strings.Contains(log.String(), b.Cookie("origo_session").Value) {
		t.Error("the log has the token")
	}
}

// The store never sees the token, and the record describes the session.
func TestRecord(t *testing.T) {
	a, f := newFake(t, map[string]string{"SESSION_ENCRYPT": "true", "SESSION_KEY": key1})
	b := sessiontest.NewBrowser(a.Client)
	a.step = func(ctx context.Context) (any, error) {
		session.Put(ctx, "word", "plaintext")
		return session.ID(ctx), session.SetUser(ctx, "7")
	}
	b.HTTP("POST /", origotest.Header("User-Agent", strings.Repeat("é", 400))).OK()
	if len(f.records) != 1 {
		t.Fatalf("%d records", len(f.records))
	}
	for id, r := range f.records {
		token := b.Cookie("origo_session").Value
		if len(id) != 64 || strings.Contains(id+string(r.Payload), token) || bytes.Contains(r.Payload, []byte("plaintext")) {
			t.Errorf("record %s: %q", id, r.Payload)
		}
		if r.UserID != "7" || r.IP != "192.0.2.1" || len(r.UserAgent) != 512 || r.ExpiresAt.Sub(r.LastActivity) != 2*time.Hour || !r.CreatedAt.Equal(a.clock.Now()) {
			t.Errorf("record = %+v", r)
		}
	}
	// A payload moved to another row does not decrypt there.
	quiet(t)
	other := sessiontest.NewBrowser(a.Client)
	a.do(other, put("word", "mine")).OK()
	var ids []string
	for id := range f.records {
		ids = append(ids, id)
	}
	f.records[ids[0]], f.records[ids[1]] = f.records[ids[1]], f.records[ids[0]]
	a.do(other, get("word")).OK().JSON("V", "none")
}

// A request that runs while another one logs out does not undo the logout, nor
// replace its cookie.
func TestSlowRequestDoesNotBringBackTheSession(t *testing.T) {
	a, f := newFake(t, nil)
	b := sessiontest.NewBrowser(a.Client)
	a.do(b, put("x", 1)).OK()
	f.beforeUpdate = func() { clear(f.records) }
	res := a.do(b, put("x", 2)).OK()
	if len(f.records) != 0 || res.Headers.Get("Set-Cookie") != "" {
		t.Errorf("records = %v, Set-Cookie = %q", f.records, res.Headers.Get("Set-Cookie"))
	}
}

// A save goes on when the client has left.
func TestSaveAfterCancel(t *testing.T) {
	a, f := newFake(t, nil)
	ctx, cancel := context.WithCancel(t.Context())
	a.step = func(ctx context.Context) (any, error) { session.Put(ctx, "x", 1); cancel(); return nil, nil }
	a.HTTP("POST /", origotest.Context(ctx))
	if f.creates != 1 {
		t.Errorf("%d creates", f.creates)
	}
}

func TestCookieDriver(t *testing.T) {
	quiet(t)
	env := map[string]string{"SESSION_DRIVER": "cookie", "SESSION_KEY": key1}
	a := newApp(t, env, nil)
	b := sessiontest.NewBrowser(a.Client)
	a.do(b, put("x", "here")).OK()
	a.do(sessiontest.NewBrowser(a.Client), put("big", strings.Repeat("x", 4096))).Status(500)
	c := *b.Cookie("origo_session")

	rotated := newApp(t, map[string]string{"SESSION_DRIVER": "cookie", "SESSION_KEY": key2, "SESSION_PREVIOUS_KEYS": key1}, nil)
	rotated.step = get("x")
	rotated.HTTP("POST /", origotest.Cookie(&c)).OK().JSON("V", "here")
	replaced := newApp(t, map[string]string{"SESSION_DRIVER": "cookie", "SESSION_KEY": key2}, nil)
	replaced.step = get("x")
	replaced.HTTP("POST /", origotest.Cookie(&c)).OK().JSON("V", "none")
	renamed := newApp(t, map[string]string{"SESSION_DRIVER": "cookie", "SESSION_KEY": key1, "SESSION_COOKIE": "admin"}, nil)
	renamed.step = get("x")
	renamed.HTTP("POST /", origotest.Cookie(&http.Cookie{Name: "admin", Value: c.Value})).OK().JSON("V", "none")
	last := byte('A')
	if c.Value[20] == last {
		last = 'B'
	}
	c.Value = c.Value[:20] + string(last) + c.Value[21:]
	a.step = get("x")
	a.HTTP("POST /", origotest.Cookie(&c)).OK().JSON("V", "none")
}

// The other channels have no session, also MCP over the HTTP server.
func TestOtherChannels(t *testing.T) {
	a := newApp(t, nil, nil)
	f := func(ctx context.Context) (any, error) {
		session.Put(ctx, "x", 1)
		if session.HasSession(ctx) || session.Has(ctx, "x") || session.ID(ctx) != "" {
			t.Error("there is a session")
		}
		for _, err := range []error{session.Regenerate(ctx), session.Invalidate(ctx), session.SetUser(ctx, "1")} {
			if !errors.Is(err, session.ErrNoSession) {
				t.Errorf("err = %v", err)
			}
		}
		return nil, nil
	}
	a.step = f
	a.CLI("run").OK()
	a.MCP("run", nil).OK()
	rpc := func(body, sid string) *origotest.Result {
		return a.HTTP("POST /mcp", origotest.Body([]byte(body)), origotest.ContentType("application/json"), origotest.Header("Mcp-Session-Id", sid))
	}
	sid := rpc(`{"jsonrpc":"2.0","id":0,"method":"initialize","params":{}}`, "").OK().Headers.Get("Mcp-Session-Id")
	ran := false
	a.step = func(ctx context.Context) (any, error) { ran = true; return f(ctx) }
	res := rpc(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"run","arguments":{}}}`, sid).OK()
	if !ran || res.Headers.Get("Set-Cookie") != "" {
		t.Errorf("ran = %v: %s", ran, res.Body)
	}
}

func TestStart(t *testing.T) {
	ctx := sessiontest.Start(t, map[string]any{"cart": 3})
	before := session.ID(ctx)
	cmd := func(ctx context.Context) error {
		session.Put(ctx, "cart", session.ValueOr(ctx, "cart", 0)+1)
		return session.SetUser(ctx, "7")
	}
	if err := cmd(ctx); err != nil {
		t.Fatal(err)
	}
	if v, _ := session.Value[int](ctx, "cart"); v != 4 || session.UserID(ctx) != "7" || session.ID(ctx) == before {
		t.Errorf("cart = %d, user %q", v, session.UserID(ctx))
	}
}

func TestStores(t *testing.T) {
	for name, env := range drivers(t) {
		if name == "cookie" {
			continue
		}
		t.Run(name, func(t *testing.T) {
			sessiontest.Run(t, func(*testing.T) session.Store { return session.OpenStore(env["SESSION_URL"]) })
		})
	}
}

// Create drops expired sessions, and the file driver nothing else in its directory.
func TestSweep(t *testing.T) {
	dir := t.TempDir()
	mine := filepath.Join(dir, "notes.txt")
	if err := os.WriteFile(mine, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(mine, time.Unix(0, 0), time.Unix(0, 0)); err != nil {
		t.Fatal(err)
	}
	for _, url := range []string{"", dir} {
		s := session.OpenStore(url)
		now := time.Now()
		for i, id := range []string{"a", "b"} {
			at := now.Add(time.Duration(i) * 3 * time.Hour)
			if err := s.Create(t.Context(), id, session.Record{Payload: []byte("x"), LastActivity: at, ExpiresAt: at.Add(time.Hour)}); err != nil {
				t.Fatal(err)
			}
		}
		_, a, _ := s.Read(t.Context(), "a")
		_, b, _ := s.Read(t.Context(), "b")
		if a || !b {
			t.Errorf("%q: a = %v, b = %v", url, a, b)
		}
	}
	if _, err := os.Stat(mine); err != nil {
		t.Error(err)
	}
}

func TestValidate(t *testing.T) {
	for _, env := range []map[string]string{
		{"SESSION_DRIVER": "hunter2"},
		{"SESSION_DRIVER": "file"},
		{"SESSION_DRIVER": "cookie"},
		{"SESSION_ENCRYPT": "true", "SESSION_KEY": "hunter2"},
		{"SESSION_DRIVER": "cookie", "SESSION_KEY": key1, "SESSION_PREVIOUS_KEYS": "hunter2"},
		{"SESSION_LIFETIME": "0s"},
		{"SESSION_ABSOLUTE_LIFETIME": "0s"},
		{"SESSION_SAME_SITE": "hunter2"},
		{"SESSION_SAME_SITE": "none", "SESSION_SECURE_COOKIE": "false"},
		{"SESSION_COOKIE": "hunter2;"},
		{"SESSION_DOMAIN": "hunter2;"},
	} {
		var stdout, stderr strings.Builder
		opts := origo.Options[core.App]{Env: origo.NewEnv(env)}
		if _, code := origo.Builtin(opts, []string{"env:check", "--example="}, &stdout, &stderr); code != 1 || strings.Contains(stdout.String()+stderr.String(), "hunter2") {
			t.Errorf("%v: exit %d: %s%s", env, code, &stdout, &stderr)
		}
	}
}

func TestDeploy(t *testing.T) {
	var stdout, stderr strings.Builder
	opts := origo.Options[core.App]{Env: origo.NewEnv(map[string]string{"SESSION_SECURE_COOKIE": "false", "SESSION_HTTP_ONLY": "false"})}
	origo.Builtin(opts, []string{"deploy:check"}, &stdout, &stderr)
	for _, want := range []string{"SESSION_DRIVER is memory", "SESSION_SECURE_COOKIE is false", "SESSION_HTTP_ONLY is false"} {
		if !strings.Contains(stdout.String()+stderr.String(), want) {
			t.Errorf("deploy:check lacks %q:\n%s%s", want, &stdout, &stderr)
		}
	}
	stdout.Reset()
	stderr.Reset()
	opts = origo.Options[core.App]{Env: origo.NewEnv(map[string]string{"SESSION_DRIVER": "cookie", "SESSION_KEY": key1})}
	origo.Builtin(opts, []string{"deploy:check"}, &stdout, &stderr)
	if !strings.Contains(stdout.String()+stderr.String(), "SESSION_DRIVER is cookie") {
		t.Errorf("deploy:check lacks the cookie warning:\n%s%s", &stdout, &stderr)
	}
}

// Only a cross-origin request with the session cookie is refused; one without it, such
// as an API call with a token, runs but gets no session, so it can't log a browser in.
func TestCrossOrigin(t *testing.T) {
	const origin = "https://app.example.com"
	from := func(site string) origotest.RequestOption { return origotest.Header("Sec-Fetch-Site", site) }
	login := func(ctx context.Context) (any, error) { return nil, session.SetUser(ctx, "alice") }
	user := func(ctx context.Context) (any, error) { return session.UserID(ctx), nil }
	for name, env := range drivers(t) {
		t.Run(name, func(t *testing.T) {
			a := newApp(t, env, func(c *session.Config) { c.SaveUninitialized = true })
			b := sessiontest.NewBrowser(a.Client)
			a.do(b, login).OK()

			a.step = func(context.Context) (any, error) { t.Error("a refused request ran"); return nil, nil }
			for _, site := range []string{"cross-site", "same-site"} {
				b.HTTP("POST /", from(site)).Status(http.StatusForbidden).JSON("code", "forbidden")
			}
			a.step = user
			b.HTTP("POST /", from("same-origin")).OK().JSON("V", "alice")

			a.step = func(ctx context.Context) (any, error) {
				session.Put(ctx, "x", 1)
				if err := session.SetUser(ctx, "mallory"); !errors.Is(err, session.ErrNoSession) {
					t.Errorf("SetUser = %v, want ErrNoSession", err)
				}
				return session.HasSession(ctx), nil
			}
			res := a.HTTP("POST /", from("cross-site"), origotest.Header("Authorization", "Bearer token")).OK().JSON("V", false)
			if c := res.Headers.Get("Set-Cookie"); c != "" {
				t.Errorf("a cross-origin request got a session: %s", c)
			}
		})
	}

	t.Run("trusted", func(t *testing.T) {
		a := newApp(t, nil, func(c *session.Config) {
			c.CrossOrigin = http.NewCrossOriginProtection()
			if err := c.CrossOrigin.AddTrustedOrigin(origin); err != nil {
				t.Fatal(err)
			}
		})
		b := sessiontest.NewBrowser(a.Client)
		trusted := origotest.Header("Origin", origin)
		a.step = login
		b.HTTP("POST /", from("cross-site"), trusted).OK()
		a.step = user
		b.HTTP("POST /", from("cross-site"), trusted).OK().JSON("V", "alice")
		b.HTTP("POST /", from("cross-site"), origotest.Header("Origin", "https://evil.example")).Status(http.StatusForbidden)
	})
}

func TestRegenerateAfterConcurrentLogout(t *testing.T) {
	for name, env := range drivers(t) {
		if name == "cookie" {
			continue
		}
		t.Run(name, func(t *testing.T) {
			a := newApp(t, env, nil)
			b := sessiontest.NewBrowser(a.Client)
			a.do(b, func(ctx context.Context) (any, error) { return nil, session.SetUser(ctx, "alice") }).OK()
			// Finish logout after the first request loads its session, before it saves.
			res := a.do(b, func(ctx context.Context) (any, error) {
				if session.UserID(ctx) != "alice" {
					t.Fatal("missing login")
				}
				err := session.Regenerate(ctx)
				a.do(b, func(other context.Context) (any, error) { return nil, session.Invalidate(other) }).OK()
				return nil, err
			}).OK()
			if c := res.Headers.Get("Set-Cookie"); c != "" {
				t.Error("late rotation issued a replacement cookie")
			}
			a.do(b, func(ctx context.Context) (any, error) { return session.UserID(ctx), nil }).OK().JSON("V", "")
		})
	}
}

func TestMountedMCPHasNoBrowserSession(t *testing.T) {
	calls := 0
	check := func(ctx context.Context) {
		calls++
		if session.HasSession(ctx) || session.UserID(ctx) != "" || !errors.Is(session.Regenerate(ctx), session.ErrNoSession) {
			t.Error("MCP inherited the browser session")
		}
	}
	cfg := &mcp.Config{Path: "/rpc/", Resources: []mcp.Resource{{Name: "item", URI: "test://item", Read: func(ctx context.Context) ([]mcp.ResourceContent, error) {
		check(ctx)
		return []mcp.ResourceContent{{Text: "ok"}}, nil
	}}}, Prompts: []mcp.Prompt{{Name: "hello", Get: func(ctx context.Context, _ map[string]string) (*mcp.PromptResult, error) {
		check(ctx)
		return &mcp.PromptResult{}, nil
	}}}}
	f := &fakeStore{records: map[string]session.Record{}}
	client := origotest.New(t, origo.Options[core.App]{Env: origo.NewEnv(nil), Config: origo.Config{Channels: []core.Channel{web.New(web.Config{}), mcp.New(*cfg)}}, Configure: func(c *origo.Config, _ *origo.Env) {
		sc := origo.Section[session.Config](c)
		sc.Store = f
		sc.SaveUninitialized = true
	}, Register: func(a *core.App) {
		a.HTTP("POST /login").Command(func(ctx context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
			if err := session.SetUser(ctx, "alice"); err != nil {
				t.Error(err)
			}
			return core.NoOutput{}, nil
		})
	}})
	b := sessiontest.NewBrowser(client)
	b.HTTP("POST /login").OK()
	for _, body := range []string{
		`{"jsonrpc":"2.0","id":1,"method":"resources/read","params":{"uri":"test://item"}}`,
		`{"jsonrpc":"2.0","id":2,"method":"prompts/get","params":{"name":"hello"}}`,
	} {
		res := b.HTTP("POST /rpc/mcp", origotest.Header("Content-Type", "application/json"), origotest.Body([]byte(body))).OK()
		if res.Headers.Get("Set-Cookie") != "" {
			t.Error("MCP set a browser cookie")
		}
	}
	if calls != 2 {
		t.Fatalf("callbacks=%d", calls)
	}
	ping := origotest.JSON(map[string]any{"jsonrpc": "2.0", "id": 3, "method": "ping"})
	if client.HTTP("POST /rpc/mcp", ping).OK().Headers.Get("Set-Cookie") != "" {
		t.Error("MCP created an empty session")
	}
	f.failRead = true
	b.HTTP("POST /rpc/mcp", ping).OK()
}

func TestSessionHelpers(t *testing.T) {
	ctx := sessiontest.Start(t, nil)
	if !session.Missing(ctx, "n") || session.Decrement(ctx, "n", 3) != -3 || session.Decrement(ctx, "n", -5) != 2 {
		t.Fatal("unexpected counter")
	}
	sessiontest.AssertHas(ctx, t, "n")
	session.Flash(ctx, "message", "hello")
	sessiontest.AssertFlashed(ctx, t, "message")
	if err := session.Regenerate(ctx); err != nil {
		t.Fatal(err)
	}
	sessiontest.AssertRegenerated(ctx, t)
	if err := session.Invalidate(ctx); err != nil {
		t.Fatal(err)
	}
	sessiontest.AssertInvalidated(ctx, t)
	if !session.Missing(ctx, "n") {
		t.Fatal("counter survived logout")
	}
}

// A login or logout takes effect also when another request removed the old session
// while it ran.
func TestLoginAndLogoutAfterConcurrentRemoval(t *testing.T) {
	login := func(ctx context.Context) error { return session.SetUser(ctx, "bob") }
	logoutFlash := func(ctx context.Context) error {
		err := session.Invalidate(ctx)
		session.Flash(ctx, "msg", "bye")
		return err
	}
	logout := func(ctx context.Context) (any, error) { return nil, session.Invalidate(ctx) }
	rotate := func(ctx context.Context) (any, error) { return nil, session.Regenerate(ctx) }
	state := func(ctx context.Context) (any, error) {
		return session.UserID(ctx) + "," + session.ValueOr(ctx, "msg", "") + "," + session.ValueOr(ctx, "old", ""), nil
	}
	for name, env := range drivers(t) {
		if name == "cookie" {
			continue
		}
		for _, tt := range []struct {
			name         string
			during       step // the other request
			change       func(context.Context) error
			want         string
			clearsCookie bool
		}{
			{"login", logout, login, "bob,,data", false},
			{"login and rotation", logout, func(ctx context.Context) error {
				return errors.Join(login(ctx), session.Regenerate(ctx))
			}, "bob,,data", false},
			{"rotation and login", logout, func(ctx context.Context) error {
				return errors.Join(session.Regenerate(ctx), login(ctx))
			}, "bob,,data", false},
			{"logout during rotation", rotate, func(ctx context.Context) error { return session.Invalidate(ctx) }, ",,", true},
			{"logout with a message", rotate, logoutFlash, ",bye,", false},
			{"logout with a message after logout", logout, logoutFlash, ",bye,", false},
		} {
			t.Run(name+"/"+tt.name, func(t *testing.T) {
				a := newApp(t, env, nil)
				b := sessiontest.NewBrowser(a.Client)
				a.do(b, func(ctx context.Context) (any, error) {
					session.Put(ctx, "old", "data")
					return nil, session.SetUser(ctx, "alice")
				}).OK()
				res := a.do(b, func(ctx context.Context) (any, error) {
					err := tt.change(ctx)
					a.do(b, tt.during).OK()
					return nil, err
				}).OK()
				c := res.Headers.Get("Set-Cookie")
				if c == "" || strings.Contains(c, "Max-Age=0") != tt.clearsCookie {
					t.Errorf("Set-Cookie = %q", c)
				}
				a.do(b, state).OK().JSON("V", tt.want)
			})
		}
	}
}

// Invalidate clears the cookie also when it opened no session; other requests leave
// such a cookie alone.
func TestInvalidateUnknownCookie(t *testing.T) {
	for name, env := range drivers(t) {
		t.Run(name, func(t *testing.T) {
			a := newApp(t, env, nil)
			planted := origotest.Cookie(&http.Cookie{Name: "origo_session", Value: strings.Repeat("A", 43)})
			a.step = get("x")
			if c := a.HTTP("POST /", planted).OK().Headers.Get("Set-Cookie"); c != "" {
				t.Errorf("a plain request: Set-Cookie = %q", c)
			}
			a.step = func(ctx context.Context) (any, error) { return nil, session.Invalidate(ctx) }
			if c := a.HTTP("POST /", planted).OK().Headers.Get("Set-Cookie"); !strings.Contains(c, "Max-Age=0") {
				t.Errorf("Invalidate: Set-Cookie = %q", c)
			}
		})
	}
}

// net/http removes the temporary files of a multipart form only from the request it
// made, so the copies of the middleware give the form back to it.
func TestMultipartFilesAreRemoved(t *testing.T) {
	for name, site := range map[string]string{"session": "same-origin", "cross-origin": "cross-site"} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("TMPDIR", dir)
			files := func() int {
				entries, err := os.ReadDir(dir)
				if err != nil {
					t.Error(err)
				}
				return len(entries)
			}
			upload := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if session.HasSession(r.Context()) != (name == "session") {
					t.Error("wrong path of the middleware")
				}
				if err := r.ParseMultipartForm(1); err != nil {
					t.Error(err)
				}
				if files() == 0 {
					t.Error("no temporary file")
				}
			})
			app, err := origo.New(origo.Options[core.App]{
				Env:      origo.NewEnv(nil),
				Config:   origo.Config{Channels: []core.Channel{web.New(web.Config{Mounts: []web.Mount{{Path: "/upload", Handler: upload}}})}},
				Register: func(*core.App) {},
			})
			if err != nil {
				t.Fatal(err)
			}
			h, err := web.Handler(app)
			if err != nil {
				t.Fatal(err)
			}
			srv := httptest.NewServer(h)
			defer srv.Close()

			var body bytes.Buffer
			form := multipart.NewWriter(&body)
			part, err := form.CreateFormFile("f", "f.txt")
			if err != nil {
				t.Fatal(err)
			}
			_, _ = part.Write(bytes.Repeat([]byte("x"), 1024))
			_ = form.Close()
			req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL+"/upload", &body)
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Content-Type", form.FormDataContentType())
			req.Header.Set("Sec-Fetch-Site", site)
			res, err := srv.Client().Do(req)
			if err != nil {
				t.Fatal(err)
			}
			_ = res.Body.Close()
			if res.StatusCode != http.StatusOK {
				t.Fatal(res.Status)
			}
			// The removal may follow the response.
			for range 200 {
				if files() == 0 {
					return
				}
				time.Sleep(10 * time.Millisecond)
			}
			t.Errorf("%d temporary files left", files())
		})
	}
}

func TestDestroyOtherSessions(t *testing.T) {
	quiet(t)
	login := func(user string) step {
		return func(ctx context.Context) (any, error) { return nil, session.SetUser(ctx, user) }
	}
	who := func(ctx context.Context) (any, error) { return session.UserID(ctx), nil }
	destroy := func(ctx context.Context) (any, error) { return nil, session.DestroyOtherSessions(ctx, "7") }
	rotateAndDestroy := func(ctx context.Context) (any, error) {
		return nil, errors.Join(session.DestroyOtherSessions(ctx, "7"), session.SetUser(ctx, "7"))
	}
	start := func(t *testing.T, store session.Store) (a *testApp, laptop, phone, other *sessiontest.Browser) {
		a = newApp(t, nil, func(c *session.Config) { c.Store = store })
		laptop, phone, other = sessiontest.NewBrowser(a.Client), sessiontest.NewBrowser(a.Client), sessiontest.NewBrowser(a.Client)
		a.do(laptop, login("7")).OK()
		a.do(phone, login("7")).OK()
		a.do(other, login("8")).OK()
		return
	}
	for name, f := range map[string]step{"same ID": destroy, "new ID": rotateAndDestroy} {
		t.Run(name, func(t *testing.T) {
			store := &userStore{fakeStore: &fakeStore{records: map[string]session.Record{}}}
			a, laptop, phone, other := start(t, store)
			a.do(laptop, f).OK()
			if len(store.records) != 2 {
				t.Errorf("%d sessions are left, want this one and the other user's", len(store.records))
			}
			a.do(laptop, who).OK().JSON("V", "7")
			a.do(phone, who).OK().JSON("V", "")
			a.do(other, who).OK().JSON("V", "8")
		})
	}
	t.Run("a store that can't find them", func(t *testing.T) {
		a, laptop, phone, _ := start(t, nil)
		a.do(laptop, rotateAndDestroy).OK()
		a.do(laptop, who).OK().JSON("V", "7")
		a.do(phone, who).OK().JSON("V", "7")
	})
	t.Run("a failure fails the response", func(t *testing.T) {
		store := &userStore{fakeStore: &fakeStore{records: map[string]session.Record{}}, fail: true}
		a, laptop, _, _ := start(t, store)
		a.do(laptop, destroy).Status(500)
	})
	if err := session.DestroyOtherSessions(t.Context(), "7"); !errors.Is(err, session.ErrNoSession) {
		t.Errorf("without a session = %v", err)
	}
}

func TestDestroyUserSessions(t *testing.T) {
	quiet(t)
	store := &userStore{fakeStore: &fakeStore{records: map[string]session.Record{}}}
	a := newApp(t, nil, func(c *session.Config) { c.Store = store })
	login := func(b *sessiontest.Browser, user string) {
		t.Helper()
		a.do(b, func(ctx context.Context) (any, error) { return nil, session.SetUser(ctx, user) }).OK()
	}
	who := func(ctx context.Context) (any, error) { return session.UserID(ctx), nil }
	laptop, phone, other, guest := sessiontest.NewBrowser(a.Client), sessiontest.NewBrowser(a.Client), sessiontest.NewBrowser(a.Client), sessiontest.NewBrowser(a.Client)
	login(laptop, "7")
	login(phone, "7")
	login(other, "8")
	a.do(guest, func(ctx context.Context) (any, error) { return nil, session.DestroyUserSessions(ctx, "7") }).OK()
	a.do(laptop, who).OK().JSON("V", "")
	a.do(phone, who).OK().JSON("V", "")
	a.do(other, who).OK().JSON("V", "8")

	// The request's own session goes too, but a login after it stays.
	login(laptop, "7")
	a.do(laptop, func(ctx context.Context) (any, error) { return nil, session.DestroyUserSessions(ctx, "7") }).OK()
	a.do(laptop, who).OK().JSON("V", "")
	login(laptop, "7")
	login(phone, "7")
	a.do(laptop, func(ctx context.Context) (any, error) {
		return nil, errors.Join(session.DestroyUserSessions(ctx, "7"), session.SetUser(ctx, "7"))
	}).OK()
	a.do(laptop, who).OK().JSON("V", "7")
	a.do(phone, who).OK().JSON("V", "")

	a.do(guest, func(ctx context.Context) (any, error) {
		if err := session.DestroyUserSessions(ctx, ""); err == nil {
			t.Error("no user was accepted")
		}
		store.fail = true
		if err := session.DestroyUserSessions(ctx, "7"); !errors.Is(err, errFailed) {
			t.Errorf("with a failing store = %v", err)
		}
		return nil, nil
	}).OK()
	if err := session.DestroyUserSessions(t.Context(), "7"); err == nil {
		t.Error("a ctx of no app was accepted")
	}
}

// origo/auth sends its remember cookie with the attributes of the session cookie.
func TestCookieAttributesForAuth(t *testing.T) {
	a := newApp(t, map[string]string{"SESSION_DOMAIN": "example.com", "SESSION_PATH": "/app", "SESSION_SAME_SITE": "strict"}, nil)
	a.do(sessiontest.NewBrowser(a.Client), func(ctx context.Context) (any, error) {
		s, ok := ctx.Value(channel.BrowserSessionKey{}).(interface {
			Cookie(name string) *http.Cookie
		})
		if !ok {
			t.Fatal("the session gives no cookie")
		}
		c := s.Cookie("remember_web")
		if c.Name != "remember_web" || c.Value != "" || c.Domain != "example.com" || c.Path != "/app" ||
			!c.Secure || !c.HttpOnly || c.SameSite != http.SameSiteStrictMode {
			t.Errorf("cookie = %+v", c)
		}
		return nil, nil
	}).OK()
}

// authSession is what origo/auth uses of the session of a request.
type authSession interface {
	Sent() bool
	Peek(key string) (user string, raw []byte)
	Vary()
	Drop() error
	Ignore()
}

func TestPeekIsNoUse(t *testing.T) {
	a := newApp(t, nil, nil)
	b := sessiontest.NewBrowser(a.Client)
	auth := func(ctx context.Context) authSession { return ctx.Value(channel.BrowserSessionKey{}).(authSession) }
	a.do(b, func(ctx context.Context) (any, error) {
		if auth(ctx).Sent() {
			t.Error("a request without a cookie sent one")
		}
		session.Flash(ctx, "status", "saved")
		return nil, session.SetUser(ctx, "7")
	}).OK()
	for _, vary := range []bool{false, true} {
		r := a.do(b, func(ctx context.Context) (any, error) {
			s := auth(ctx)
			if user, raw := s.Peek("status"); user != "7" || string(raw) != `"saved"` || !s.Sent() {
				t.Errorf("Peek = %q, %s; Sent = %v", user, raw, s.Sent())
			}
			if vary {
				s.Vary()
			}
			return nil, nil
		}).OK()
		if got := r.Headers.Get("Vary") != ""; got != vary {
			t.Errorf("Vary = %q, want one: %v", r.Headers.Values("Vary"), vary)
		}
	}
	a.do(b, get("status")).OK().JSON("V", "saved")
}

// A request that another credential authenticates does not extend the session or start one.
func TestIgnore(t *testing.T) {
	store := &fakeStore{records: map[string]session.Record{}}
	a := newApp(t, nil, func(c *session.Config) { c.Store, c.SaveUninitialized = store, true })
	b := sessiontest.NewBrowser(a.Client)
	nothing := func(context.Context) (any, error) { return nil, nil }
	ignore := func(ctx context.Context) (any, error) {
		ctx.Value(channel.BrowserSessionKey{}).(authSession).Ignore()
		return nil, nil
	}
	a.do(b, ignore).OK().Header("Set-Cookie", "").Header("Vary", "")
	if len(store.records) != 0 {
		t.Errorf("%d sessions were started", len(store.records))
	}
	a.do(b, nothing).OK()
	a.clock.Travel(time.Hour)
	a.do(b, ignore).OK().Header("Set-Cookie", "").Header("Vary", "")
	if r := a.do(b, nothing).OK(); r.Headers.Get("Set-Cookie") == "" {
		t.Error("a request that uses the session did not extend it")
	}
}

// A dropped session is gone, but nothing tells the browser: another request may just have
// sent it a new cookie.
func TestDrop(t *testing.T) {
	quiet(t)
	a, store := newFake(t, nil)
	b := sessiontest.NewBrowser(a.Client)
	drop := func(ctx context.Context) error { return ctx.Value(channel.BrowserSessionKey{}).(authSession).Drop() }
	login := func(ctx context.Context) (any, error) { return nil, session.SetUser(ctx, "7") }
	a.do(b, login).OK()
	r := a.do(b, func(ctx context.Context) (any, error) {
		err := drop(ctx)
		return session.UserID(ctx), err
	}).OK().JSON("V", "")
	if c := r.Headers.Values("Set-Cookie"); len(c) != 0 || len(store.records) != 0 {
		t.Errorf("Set-Cookie = %q, %d sessions are left", c, len(store.records))
	}
	// A login in the same request starts a new session.
	a.do(b, login).OK()
	a.do(b, func(ctx context.Context) (any, error) {
		return nil, errors.Join(drop(ctx), session.SetUser(ctx, "8"))
	}).OK()
	a.do(b, func(ctx context.Context) (any, error) { return session.UserID(ctx), nil }).OK().JSON("V", "8")
	if len(store.records) != 1 {
		t.Errorf("%d sessions, want the new one", len(store.records))
	}
}
