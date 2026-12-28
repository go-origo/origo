package authe2e_test

import (
	"context"
	"maps"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/auth"
	"github.com/go-origo/origo/auth/authtest"
	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/database/model"
	"github.com/go-origo/origo/session"
	sessiondb "github.com/go-origo/origo/session/database"
	origotest "github.com/go-origo/origo/testing"

	"github.com/go-origo/origo/auth/internal/authe2e/app"
	"github.com/go-origo/origo/auth/internal/authe2e/models"
	"github.com/go-origo/origo/auth/internal/authe2e/users"
)

type confirmInput struct {
	Password string `json:"password" validate:"required"`
}

func confirm(ctx context.Context, in confirmInput) (core.NoOutput, core.NoErrors) {
	err := auth.ConfirmPassword(ctx, in.Password)
	return core.NoOutput{}, err
}

func done(context.Context, core.NoInput) (core.NoOutput, core.NoErrors) { return core.NoOutput{}, nil }

func sensitive(a *app.App) {
	a.WithAuth().HTTP("POST /confirm-password").WS("confirm").Command(confirm)
	a.RequirePassword().HTTP("DELETE /account").WS("account.delete").MCP("account_delete").CLI("account delete").Command(done)
	a.RequirePassword(10 * time.Minute).HTTP("POST /payouts").Command(done)
	a.RequirePassword(-1).HTTP("POST /zero").Command(done)
	a.HTTP("GET /confirmed").Command(func(ctx context.Context, _ viewer) (core.NoOutput, core.Err[auth.PasswordConfirmationRequired]) {
		err := auth.PasswordConfirmed(ctx)
		return core.NoOutput{}, err
	})
}

func (b *browser) confirm() *browser {
	b.e.t.Helper()
	b.post("POST /confirm-password", confirmInput{password}).OK()
	return b
}

func TestConfirmPassword(t *testing.T) {
	clock := origotest.FreezeTime(time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC))
	e := start(t, setup{routes: sensitive, options: []origotest.Option{origotest.WithClock(clock)}})
	e.HTTP("DELETE /account").Status(401).Code("unauthenticated")
	e.HTTP("GET /confirmed").Status(423)
	e.HTTP("POST /confirm-password", origotest.JSON(confirmInput{password})).Status(401)

	laptop, phone := e.browser().login(false), e.browser().login(false)
	refused := func(b *browser, targets ...string) {
		t.Helper()
		for _, target := range targets {
			r := b.send(target).Status(423).Code("password_confirmation_required").Category(core.CategoryForbidden)
			if r.Err.Message != "Password confirmation required." {
				t.Errorf("message = %q", r.Err.Message)
			}
		}
	}
	refused(laptop, "DELETE /account", "POST /payouts", "GET /confirmed") // the login does not count
	laptop.post("POST /confirm-password", confirmInput{"wrong"}).
		Status(422).Code("invalid_input").Field("password", "The provided password is incorrect.")
	refused(laptop, "DELETE /account")

	laptop.confirm()
	for _, target := range []string{"DELETE /account", "POST /payouts", "GET /confirmed", "POST /zero"} {
		laptop.send(target).OK()
	}
	refused(phone, "DELETE /account") // another session of the same user

	clock.Travel(10*time.Minute - 1)
	laptop.send("POST /payouts").OK()
	clock.Travel(1)
	refused(laptop, "POST /payouts")
	clock.Travel(80 * time.Minute) // in two steps, since the session ends after 2 hours without a request
	laptop.send("DELETE /account").OK()
	clock.Travel(90*time.Minute - 1)
	laptop.send("DELETE /account").OK()
	laptop.send("GET /confirmed").OK()
	laptop.send("POST /zero").OK()
	clock.Travel(1)
	refused(laptop, "DELETE /account", "GET /confirmed", "POST /zero")

	laptop.confirm()
	clock.Travel(-1)
	refused(laptop, "DELETE /account") // a confirmation of the future
}

func TestConfirmPasswordIsThrottled(t *testing.T) {
	clock := origotest.FreezeTime(time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC))
	e := start(t, setup{routes: sensitive, options: []origotest.Option{origotest.WithClock(clock)}})
	ana, bob := e.browser().login(false), e.browser()
	bob.post("POST /login", users.LoginInput{Email: "bob@example.com", Password: password}).OK()
	wrong := func(n int) {
		t.Helper()
		for range n {
			ana.post("POST /confirm-password", confirmInput{"wrong"}).Status(422)
		}
	}
	wrong(4)
	ana.confirm() // clears the count
	wrong(5)
	const wait = "Too many attempts. Please try again in 12 seconds."
	ana.post("POST /confirm-password", confirmInput{password}).Status(429).Code("too_many_attempts").
		Category(core.CategoryLimited).Field("password", wait).Header("Retry-After", "12")
	e.browser().login(false).post("POST /confirm-password", confirmInput{password}).Status(429) // the login has its own count
	bob.confirm()
	clock.Travel(12 * time.Second)
	ana.confirm().send("DELETE /account").OK()
}

// The confirmation belongs to one login, user and password.
func TestConfirmationEnds(t *testing.T) {
	e := start(t, setup{routes: func(a *app.App) {
		sensitive(a)
		a.WithAuth().HTTP("POST /regenerate").Command(func(ctx context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
			err := session.Regenerate(ctx)
			return core.NoOutput{}, err
		})
	}})
	b := e.browser().login(true).confirm()
	before := b.jar[sessionCookie].Value
	b.send("POST /regenerate").OK()
	if b.jar[sessionCookie].Value == before {
		t.Fatal("the session kept its ID")
	}
	b.send("DELETE /account").OK()

	for _, tc := range []struct {
		name string
		end  func()
	}{
		{"login", func() { b.login(false) }},
		{"logout", func() { b.send("POST /logout-device").OK(); b.login(false) }},
		{"other user", func() {
			b.post("POST /login", users.LoginInput{Email: "bob@example.com", Password: password}).OK()
		}},
		{"LogoutOtherDevices", func() { b.post("POST /logout-others", users.LogoutOthersInput{Password: password}).OK() }},
		{"UpdatePassword", func() {
			b.post("PUT /password", users.UpdatePasswordInput{CurrentPassword: password, Password: password}).OK()
		}},
		{"remember cookie", func() { b.login(true).confirm().forgetSession() }},
	} {
		b.confirm().send("DELETE /account").OK()
		tc.end()
		if r := b.send("DELETE /account"); r.StatusCode != 423 {
			t.Errorf("%s: status = %d, want 423", tc.name, r.StatusCode)
		}
	}
}

// The confirmation is for the browser that made it, not for a copy of its cookie, and an
// older request that ends later does not undo it.
func TestConfirmPasswordRenewsTheSession(t *testing.T) {
	for name, configure := range map[string]func(*origo.Config, *auth.Config){"memory": nil, "database": databaseSessions} {
		t.Run(name, func(t *testing.T) {
			started, finish := make(chan struct{}), make(chan struct{})
			e := start(t, setup{configure: configure, routes: func(a *app.App) {
				sensitive(a)
				a.WithAuth().HTTP("POST /slow").Command(func(ctx context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
					session.Put(ctx, "cart", 1)
					close(started)
					<-finish
					return core.NoOutput{}, nil
				})
			}})
			if configure != nil {
				e.db(sessiondb.CreateTable)
			}
			b, thief, tab := e.browser().login(false), e.browser(), e.browser()
			thief.jar, tab.jar = maps.Clone(b.jar), maps.Clone(b.jar)

			slow := make(chan *origotest.Result)
			go func() { slow <- tab.send("POST /slow") }()
			<-started
			b.confirm()
			close(finish)
			r := (<-slow).OK()
			if got := r.Headers.Values("Set-Cookie"); len(got) > 0 {
				t.Errorf("the older request sent cookies: %v", got)
			}

			thief.send("DELETE /account").Status(401)
			b.send("DELETE /account").OK()
		})
	}
}

// A caller that has no session of its own never passes, even next to a confirmed one.
func TestTokenNeverConfirmsThePassword(t *testing.T) {
	var secret *core.Command[core.NoInput, core.NoOutput]
	e := start(t, setup{routes: func(a *app.App) {
		sensitive(a)
		secret = a.RequirePassword().Command(done)
		a.Public().HTTP("POST /nested").Command(func(ctx context.Context, _ core.NoInput) (core.NoOutput, core.Err[auth.PasswordConfirmationRequired]) {
			out, err := secret.Call(ctx, core.NoInput{})
			return out, err
		})
		a.Public().HTTP("POST /impersonate").Command(func(ctx context.Context, _ core.NoInput) (core.NoOutput, core.Err[auth.PasswordConfirmationRequired]) {
			bob, err := model.Find[models.User](ctx, 2)
			if err != nil {
				return core.NoOutput{}, err
			}
			out, err := secret.Call(auth.WithUser(ctx, &bob), core.NoInput{})
			return out, err
		})
	}})
	ana := e.browser().login(false).confirm()
	for _, target := range []string{"DELETE /account", "GET /confirmed"} {
		e.HTTP(target, token(anaToken)).Status(423)
		ana.send(target, token(anaToken)).Status(423).Code("password_confirmation_required")
		ana.send(target).OK()
	}
	e.HTTP("POST /confirm-password", token(anaToken), origotest.JSON(confirmInput{password})).Status(500)
	e.MCP("account_delete", nil, token(anaToken)).Code("password_confirmation_required").Category(core.CategoryForbidden)
	e.CLI("account", "delete", "--token", anaToken).Category(core.CategoryForbidden)

	ana.send("POST /nested").OK()
	ana.send("POST /impersonate").Status(423)
	ana.send("DELETE /account", authtest.ActingAs(t.Context(), &e.bob)).Status(423)
}

func TestConfirmationOnWebSocket(t *testing.T) {
	e := start(t, setup{routes: sensitive})
	b := e.browser().login(false)
	srv := httptest.NewServer(handler(t, e.app))
	defer srv.Close()
	call := func(c wsConn, method, input, want string) {
		t.Helper()
		if got := c.call(t, method, input); !strings.Contains(got, want) {
			t.Errorf("%s = %s, want %s", method, got, want)
		}
	}
	early := b.dial(srv)
	call(early, "account.delete", `{}`, `"password_confirmation_required"`)
	call(early, "account.delete", `{}`, `"forbidden"`)
	call(early, "confirm", `{"password":"correct horse"}`, `"internal"`) // the session is read-only
	b.confirm()
	early.expectRevoked(t)
	call(b.dial(srv), "account.delete", `{}`, `"output"`)
	call(dial(t, srv, "Authorization: Bearer "+anaToken), "account.delete", `{}`, `"forbidden"`)
	call(dial(t, srv, "X-None: 1"), "account.delete", `{}`, `"unauthenticated"`)
}

func TestActingAsWithPasswordConfirmed(t *testing.T) {
	e := start(t, setup{routes: func(a *app.App) {
		sensitive(a)
		a.WithAuth().HTTP("POST /as-bob").Command(func(ctx context.Context, _ core.NoInput) (core.NoOutput, core.Err[auth.PasswordConfirmationRequired]) {
			err := auth.PasswordConfirmed(auth.WithUser(ctx, &e2eUser))
			return core.NoOutput{}, err
		})
	}})
	e2eUser = e.bob
	confirmed := authtest.ActingAs(t.Context(), &e.ana, authtest.PasswordConfirmed())
	e.HTTP("DELETE /account", authtest.ActingAs(t.Context(), &e.ana)).Status(423)
	e.HTTP("DELETE /account", confirmed).OK()
	e.HTTP("GET /confirmed", confirmed).OK()
	e.MCP("account_delete", nil, confirmed).OK()
	e.HTTP("POST /as-bob", confirmed).Status(423) // for that user only
	e.HTTP("DELETE /account", authtest.ActingAs[models.User](t.Context(), nil, authtest.PasswordConfirmed())).Status(401)
}
