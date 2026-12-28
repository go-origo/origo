package auth_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/go-origo/origo/auth"
	"github.com/go-origo/origo/auth/authtest"
	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/hash"
	"github.com/go-origo/origo/internal/channel"
	origotest "github.com/go-origo/origo/testing"
	"github.com/go-origo/origo/web"
)

type confirmInput struct {
	Password string `json:"password" validate:"required"`
}

func confirm(ctx context.Context, in confirmInput) (core.NoOutput, core.NoErrors) {
	err := auth.ConfirmPassword(ctx, in.Password)
	return core.NoOutput{}, err
}

func deleteAccount(context.Context, core.NoInput) (core.NoOutput, core.NoErrors) {
	return core.NoOutput{}, nil
}

func TestRequirePassword(t *testing.T) {
	ana := &user{Name: "ana"}
	var built *app
	var mark *core.Command[core.NoInput, core.NoOutput]
	c := origotest.New(t, options(app{}, ana, func(a *app) {
		built = a
		a.Public().HTTP("POST /login").Command(func(ctx context.Context, in loginInput) (core.NoOutput, core.NoErrors) {
			var err error
			if ana.Password, err = hash.Make(ctx, in.Password); err != nil {
				return core.NoOutput{}, err
			}
			err = auth.Login(ctx, ana, false)
			return core.NoOutput{}, err
		})
		a.WithAuth().HTTP("POST /confirm-password").Command(confirm)
		mark = a.Public().HTTP("POST /mark").Command(func(ctx context.Context, _ core.NoInput) (core.NoOutput, core.Err[auth.Unauthenticated]) {
			err := auth.MarkPasswordConfirmed(channel.Key{}, ctx)
			return core.NoOutput{}, err
		})
		secure := a.RequirePassword().Branch()
		secure.HTTP("DELETE /account").Command(deleteAccount)
	}))
	c.HTTP("DELETE /account").Status(401)
	c.HTTP("DELETE /account", authtest.ActingAs(t.Context(), ana)).Status(423).Code("password_confirmation_required")
	c.HTTP("DELETE /account", authtest.ActingAs(t.Context(), ana, authtest.PasswordConfirmed())).OK()

	login := c.HTTP("POST /login", origotest.JSON(loginInput{Name: "ana", Password: "correct horse"})).OK()
	session := origotest.Header("Cookie", strings.Split(login.Headers.Get("Set-Cookie"), ";")[0])
	c.HTTP("DELETE /account", session).Status(423)
	c.HTTP("POST /confirm-password", session, origotest.JSON(confirmInput{"correct horse"})).OK()
	c.HTTP("DELETE /account", session).OK()

	if _, err := mark.Call(t.Context(), core.NoInput{}); err == nil {
		t.Error("confirmed without a session")
	}
	c.HTTP("POST /mark").Status(401)
	login = c.HTTP("POST /login", origotest.JSON(loginInput{Name: "ana", Password: "correct horse"})).OK()
	session = origotest.Header("Cookie", strings.Split(login.Headers.Get("Set-Cookie"), ";")[0])
	c.HTTP("DELETE /account", session).Status(423)
	c.HTTP("POST /mark", session).OK()
	c.HTTP("DELETE /account", session).OK()

	spec, err := web.Spec(built)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(spec), `"423"`) || !strings.Contains(string(spec), "password_confirmation_required") {
		t.Errorf("OpenAPI does not document the 423: %s", spec)
	}
}

// TestErrorIdentity guards the Go 1.27.4 Result[L] conversion bug (AGENTS.md).
func TestErrorIdentity(t *testing.T) {
	var secure, inside *core.Command[core.NoInput, core.NoOutput]
	origotest.New(t, options(app{}, &user{}, func(a *app) {
		secure = a.RequirePassword().Command(deleteAccount)
		inside = a.Command(func(ctx context.Context, _ core.NoInput) (core.NoOutput, core.Err[auth.PasswordConfirmationRequired]) {
			err := auth.PasswordConfirmed(ctx)
			return core.NoOutput{}, err
		})
	}))
	ctx := auth.WithUser(t.Context(), &user{Name: "ana"})
	for _, cmd := range []*core.Command[core.NoInput, core.NoOutput]{secure, inside} {
		if _, err := cmd.Call(ctx, core.NoInput{}); !errors.Is(err, auth.PasswordConfirmationRequired{}) {
			t.Errorf("err = %#v, want PasswordConfirmationRequired", err)
		}
	}
}

func TestOnlyOneDuration(t *testing.T) {
	for name, call := range map[string]func(){
		"RequirePassword":   func() { new(app).RequirePassword(1, 2) },
		"PasswordConfirmed": func() { _ = auth.PasswordConfirmed(auth.WithUser(t.Context(), &user{}), 1, 2) },
	} {
		func() {
			defer func() {
				if got, want := recover(), "auth: "+name+" takes at most one duration"; got != want {
					t.Errorf("panic = %v, want %s", got, want)
				}
			}()
			call()
		}()
	}
}
