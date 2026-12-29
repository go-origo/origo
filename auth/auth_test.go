package auth_test

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"testing"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/auth"
	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/hash"
	origotest "github.com/go-origo/origo/testing"
	"github.com/go-origo/origo/web"
)

// The tests against databases are in internal/authe2e, which builds only in the
// workspace. This one also runs for a release of the module.

type user struct {
	Name     string `json:"name"`
	Password string `json:"-"`
}

func (u user) AuthIdentifier() string  { return u.Name }
func (u user) AuthPassword() string    { return u.Password }
func (user) AuthRememberToken() string { return "" }

// oneUser is an auth.Users that knows Ana.
type oneUser struct{ ana *user }

func (o oneUser) Find(_ context.Context, id string) (*user, error) {
	if id != o.ana.Name {
		return nil, auth.ErrUserNotFound
	}
	return o.ana, nil
}

func (o oneUser) FindForLogin(ctx context.Context, login string) (*user, error) {
	return o.Find(ctx, login)
}
func (o oneUser) FindByEmail(ctx context.Context, email string) (*user, error) {
	return o.Find(ctx, email)
}
func (oneUser) UpdatePassword(context.Context, *user, string) (bool, error) { return true, nil }
func (oneUser) UpdateRememberToken(context.Context, *user, string) error    { return nil }

type account = struct {
	User user `ext:"auth"`
}

type loginInput struct {
	Name     string `json:"name"`
	Password string `json:"password"`
}

func me(_ context.Context, in account) (user, core.NoErrors) { return in.User, nil }

func options[S any](app S, ana *user, routes func(*S)) origo.Options[S] {
	return origo.Options[S]{
		App:    app,
		Config: origo.Config{Channels: []core.Channel{web.New(web.Config{})}},
		Env:    origo.NewEnv(map[string]string{"HASH_DRIVER": "bcrypt", "HASH_BCRYPT_COST": "4"}),
		Configure: func(cfg *origo.Config, _ *origo.Env) {
			origo.Section[auth.Config](cfg).Users = oneUser{ana}
		},
		Register: routes,
	}
}

type app struct {
	core.Core[app]
	auth.Auth[app, user]
}

func TestLoginAndLogout(t *testing.T) {
	ana := &user{Name: "ana"}
	c := origotest.New(t, options(app{}, ana, func(a *app) {
		a.Public().HTTP("POST /register").Command(func(ctx context.Context, in loginInput) (core.NoOutput, core.NoErrors) {
			var err error
			ana.Password, err = hash.Make(ctx, in.Password)
			return core.NoOutput{}, err
		})
		a.Public().HTTP("POST /login").Command(func(ctx context.Context, in loginInput) (core.NoOutput, core.NoErrors) {
			err := auth.Attempt(ctx, in.Name, in.Password, false)
			return core.NoOutput{}, err
		})
		a.HTTP("GET /me").Command(me)
		a.WithAuth().HTTP("POST /logout").Command(func(ctx context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
			err := auth.Logout(ctx)
			return core.NoOutput{}, err
		})
	}))
	in := loginInput{Name: "ana", Password: "correct horse"}
	c.HTTP("POST /register", origotest.JSON(in)).OK()
	c.HTTP("GET /me").Status(401)
	c.HTTP("POST /login", origotest.JSON(loginInput{Name: "ana", Password: "wrong"})).Status(422)
	r := c.HTTP("POST /login", origotest.JSON(in)).OK()
	cookie, err := http.ParseSetCookie(r.Headers.Get("Set-Cookie"))
	if err != nil {
		t.Fatal(err)
	}
	c.HTTP("GET /me", origotest.Cookie(cookie)).OK().JSON("name", "ana")
	c.HTTP("POST /logout", origotest.Cookie(cookie)).OK()
	c.HTTP("GET /me", origotest.Cookie(cookie)).Status(401)

	for range 5 {
		c.HTTP("POST /login", origotest.JSON(loginInput{Name: "ana", Password: "wrong"})).Status(422)
	}
	c.HTTP("POST /login", origotest.JSON(in)).Status(429).Code("too_many_attempts")
}

func TestFailedListenerIsReported(t *testing.T) {
	broken := errors.New("the mail server is down")
	opts := options(app{}, &user{Name: "ana"}, func(a *app) {
		a.ON(auth.Event[auth.LoggedIn[user]]()).Command(func(context.Context, auth.LoggedIn[user]) (core.NoOutput, core.NoErrors) {
			return core.NoOutput{}, broken
		})
		a.Public().HTTP("POST /login").Command(func(ctx context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
			err := auth.Login(ctx, &user{Name: "ana"}, false)
			return core.NoOutput{}, err
		})
	})
	origotest.New(t, opts).HTTP("POST /login").OK().Reported(broken)
}

// audit adds a hook that takes the user to every command.
type audit[S any] struct{ core.Ext[S] }

func (audit[S]) Setup(app *core.App) error {
	//origo:ignore unclosed -- in Setup it runs on every command
	app.Before(func(ctx context.Context, _ struct {
		User *user `ext:"auth"`
	}) (context.Context, core.NoErrors) {
		return ctx, nil
	})
	return nil
}

// Audit is exported because App types embed extensions by an exported name.
type Audit[S any] = audit[S]

type auditFirst struct {
	core.Core[auditFirst]
	Audit[auditFirst]
	auth.Auth[auditFirst, user]
}

type auditLast struct {
	core.Core[auditLast]
	auth.Auth[auditLast, user]
	Audit[auditLast]
}

// Hooks run in the order the App embeds its extensions.
func TestHookOfAnotherExtensionTakesTheUser(t *testing.T) {
	var log strings.Builder
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&log, nil)))
	defer slog.SetDefault(previous)

	origotest.New(t, options(auditLast{}, &user{}, func(a *auditLast) { a.HTTP("GET /me").Command(me) })).
		HTTP("GET /me").Status(401)
	origotest.New(t, options(auditFirst{}, &user{}, func(a *auditFirst) { a.HTTP("GET /me").Command(me) })).
		HTTP("GET /me").Status(500)
	if !strings.Contains(log.String(), "embed auth.Auth before the extension") {
		t.Errorf("log = %s", log.String())
	}
}
