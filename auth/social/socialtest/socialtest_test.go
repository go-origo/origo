package socialtest_test

import (
	"context"
	"errors"
	"net/url"
	"testing"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/session/sessiontest"
	origotest "github.com/go-origo/origo/testing"
	"github.com/go-origo/origo/web"

	"github.com/go-origo/origo/auth/social"
	"github.com/go-origo/origo/auth/social/socialtest"
)

type app struct{ core.Core[app] }

type answer struct {
	Name   string `json:"name"`
	Token  string `json:"token"`
	Domain any    `json:"domain"`
}

func TestIsolate(t *testing.T) {
	var failed error
	o, fake := socialtest.Isolate(origo.Options[app]{
		Config: origo.Config{Channels: []core.Channel{web.New(web.Config{})}},
		// Isolate also replaces the local driver, whatever APP_ENV is.
		Env: origo.NewEnv(map[string]string{"SOCIAL_DRIVER": "local", "APP_URL": "https://api.example.com"}),
		Register: func(a *app) {
			a.HTTP("GET /auth/google").Command(func(ctx context.Context, _ core.NoInput) (core.Redirect, core.NoErrors) {
				to, err := social.Redirect(ctx, social.Google)
				return to, err
			})
			a.HTTP("GET /auth/google/callback").Command(func(ctx context.Context, in social.Callback) (answer, core.NoErrors) {
				profile, err := social.User(ctx, social.Google, in)
				if failed = err; err != nil {
					return answer{}, err
				}
				return answer{Name: profile.Name, Token: profile.Token.Access, Domain: profile.Raw["hd"]}, nil
			})
		},
	})
	c := origotest.New(t, o)
	b := sessiontest.NewBrowser(c)
	login := func() string {
		t.Helper()
		callback, err := url.Parse(b.HTTP("GET /auth/google").Status(302).Headers.Get("Location"))
		if err != nil {
			t.Fatal(err)
		}
		return "GET " + callback.RequestURI()
	}
	b.HTTP("GET /auth/google").Status(500) // before Login or Deny

	fake.Login(social.Google, social.Profile{ID: "1", Name: "Eva", Token: social.Token{Access: "a"}, Raw: map[string]any{"hd": "example.com"}})
	callback := login()
	c.HTTP(callback).Status(403) // another browser
	b.HTTP(callback).OK().JSON("name", "Eva").JSON("token", "a").JSON("domain", "example.com")
	b.HTTP(callback).Status(403) // again

	fake.Deny(social.Google)
	b.HTTP(login()).Status(403)
	if !errors.Is(failed, social.ErrDenied) {
		t.Errorf("the error is %v", failed)
	}
	fake.Login(social.Google, social.Profile{ID: "2", Name: "Bob"})
	b.HTTP(login()).OK().JSON("name", "Bob")
}

func TestRun(t *testing.T) {
	socialtest.Run(t, func(url string) social.OAuth2 {
		return social.OAuth2{AuthorizeURL: url + "/oauth/authorize", TokenURL: url + "/oauth/token", User: social.UserInfo(url + "/oauth/userinfo")}
	}, map[string]string{
		"/oauth/userinfo": `{"sub":"42","name":"Eva","email":"eva@example.com","email_verified":true}`,
	}, social.Profile{ID: "42", Name: "Eva", Email: "eva@example.com", EmailVerified: true, Raw: map[string]any{
		"sub": "42", "name": "Eva", "email": "eva@example.com", "email_verified": true,
	}})
}
