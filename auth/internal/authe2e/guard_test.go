package authe2e_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/auth"
	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/cron"
	"github.com/go-origo/origo/database/model"
	origotest "github.com/go-origo/origo/testing"

	"github.com/go-origo/origo/auth/internal/authe2e/apitokens"
	"github.com/go-origo/origo/auth/internal/authe2e/app"
	"github.com/go-origo/origo/auth/internal/authe2e/models"
	"github.com/go-origo/origo/auth/internal/authe2e/users"
)

type viewer struct {
	User *models.User `ext:"auth"`
}

// Viewer is embedded by inputs.
type Viewer struct {
	User *models.User `ext:"auth"`
}

// Middleware, listeners and the command see one user, also when they make a Call, which has
// no headers for the request guards.
func TestNestedCallsAndTheRequestGuard(t *testing.T) {
	var who *core.Command[viewer, name]
	var seen []string
	e := start(t, setup{routes: func(a *app.App) {
		who = a.Command(func(ctx context.Context, in viewer) (name, core.NoErrors) {
			if in.User == nil {
				return name{"guest"}, nil
			}
			return name{in.User.Name + " " + auth.User[models.User](ctx).Name}, nil
		})
		ask := func(ctx context.Context, _ core.NoInput, next core.Next) core.NoErrors {
			if _, err := who.Call(ctx, viewer{}); err != nil {
				return err
			}
			err := next(ctx)
			return err
		}
		a.With(ask).HTTP("GET /me2").Command(users.Me)
		a.ON(auth.Event[auth.UserAuthenticated[models.User]]()).Command(func(_ context.Context, in struct {
			auth.UserAuthenticated[models.User]
			Viewer *models.User `ext:"auth"`
		}) (core.NoOutput, core.NoErrors) {
			seen = append(seen, in.Viewer.Name)
			return core.NoOutput{}, nil
		})
		// A credential given to a nested Call counts for that Call only.
		a.Public().HTTP("GET /ask").Command(func(ctx context.Context, _ core.NoInput) (name, core.NoErrors) {
			as, err := who.Call(core.WithInput(ctx, apitokens.Token{Header: "Bearer " + anaToken}), viewer{})
			if err != nil {
				return name{}, err
			}
			own, err := who.Call(ctx, viewer{})
			return name{as.Name + ", " + own.Name}, err
		})
	}})
	bob := e.browser()
	bob.post("POST /login", users.LoginInput{Email: "bob@example.com", Password: password}).OK()
	seen = nil
	for _, target := range []string{"GET /me", "GET /me2"} {
		e.HTTP(target, token(anaToken)).OK().JSON("name", "Ana")
		bob.send(target, token(anaToken)).OK().JSON("name", "Ana")
	}
	bob.send("PATCH /posts/1", token(anaToken), origotest.JSON(name{})).Status(400)
	bob.send("PATCH /posts/1", token(anaToken), origotest.JSON(map[string]string{"title": "x"})).OK()
	if len(seen) != 0 {
		t.Errorf("with Ana's token the session logged in %q", seen)
	}
	bob.send("GET /me2").OK().JSON("name", "Bob")
	if strings.Join(seen, " ") != "Bob" {
		t.Errorf("listener saw %q", seen)
	}
	bob.send("GET /ask").OK().JSON("name", "Ana Ana, Bob Bob")
	e.HTTP("GET /ask").OK().JSON("name", "Ana Ana, guest")
}

// With a session or remember cookie of Bob and a token of Ana, the call is Ana's from the
// start, whatever happens to Bob.
func TestRequestGuardComesBeforeTheSession(t *testing.T) {
	fail := &failNth{}
	var saw string
	e := start(t, setup{configure: func(_ *origo.Config, c *auth.Config) { c.Users = failingUsers{failNth: fail} }, routes: func(a *app.App) {
		a.With(func(ctx context.Context, _ core.NoInput, next core.Next) core.NoErrors {
			saw = auth.ID(ctx)
			err := next(ctx)
			return err
		}).HTTP("GET /seen").Command(users.Me)
	}})
	bob := e.browser()
	bob.post("POST /login", users.LoginInput{Email: "bob@example.com", Password: password, Remember: true}).OK()
	for range 2 {
		fail.n.Store(1) // the next lookup of a session's user
		r := bob.send("GET /seen", token(anaToken)).OK().JSON("name", "Ana")
		if saw != "1" || len(r.Headers.Values("Set-Cookie")) != 0 || fail.n.Load() != 1 {
			t.Errorf("middleware saw %q, Set-Cookie = %q", saw, r.Headers.Values("Set-Cookie"))
		}
		fail.n.Store(0)
		bob.send("GET /seen").OK().JSON("name", "Bob")
		if saw != "2" {
			t.Errorf("without the token middleware saw %q", saw)
		}
		bob.forgetSession()
	}
}

// In Laravel a guard reads the request only at its turn, and one that finds nothing it
// can use returns nil.
func TestGuardInputThatDoesNotBind(t *testing.T) {
	type number struct {
		Key int `http:"header=X-Key"`
	}
	type required struct {
		Key string `http:"header=X-Req" validate:"required"`
	}
	ran := 0
	e := start(t, setup{configure: func(_ *origo.Config, c *auth.Config) {
		c.Guard = auth.Via(apitokens.User).Or(func(_ context.Context, in number) (*models.User, error) {
			ran++
			return nil, nil
		}).Or(func(ctx context.Context, in required) (*models.User, error) {
			if in.Key != "bob" { // on the CLI, where the input has no key to require
				return nil, nil
			}
			user, err := model.Find[models.User](ctx, 2)
			return auth.Found(&user, err)
		}).Or(func(_ context.Context, in failing) (*models.User, error) { return nil, nil })
	}, routes: func(a *app.App) {
		a.CRON("@daily").CLI("who").Command(func(_ context.Context, in viewer) (core.NoOutput, core.NoErrors) { return core.NoOutput{}, nil })
	}, options: []origotest.Option{origotest.WithConfig(func(c *origo.Config) { c.Channels = append(c.Channels, cron.New(cron.Config{})) })}})
	bad := origotest.Header("X-Key", "abc")
	e.HTTP("GET /me", token(anaToken), bad).OK().JSON("name", "Ana")
	e.HTTP("GET /me", bad).Status(401)
	e.HTTP("GET /posts/1", bad).Status(404)
	if ran != 0 {
		t.Error("a guard ran with an input that did not bind")
	}
	e.HTTP("GET /me", bad, origotest.Header("X-Req", "bob")).OK().JSON("name", "Bob")
	e.CLI("who").OK()
	// Only the input's own faults are a guest's.
	e.HTTP("GET /me", origotest.Header("X-Fail", "yes")).Status(500)
}

type failing struct {
	Fail string `http:"header=X-Fail"`
}

func (f failing) Validate(context.Context) error {
	if f.Fail != "" {
		return errors.New("the database is down")
	}
	return nil
}
