package authe2e_test

import (
	"net/url"
	"testing"

	"github.com/go-origo/origo/auth/social"
	"github.com/go-origo/origo/auth/social/socialtest"
	"github.com/go-origo/origo/database/dbtest"
	"github.com/go-origo/origo/session/sessiontest"
	origotest "github.com/go-origo/origo/testing"

	"github.com/go-origo/origo/auth/internal/authe2e/users"
)

func TestLoginWithGoogle(t *testing.T) {
	o, fake := socialtest.Isolate(options(setup{}))
	o, _ = dbtest.Isolate(t, o)
	c := origotest.New(t, o)
	c.CLI("migrate", "--yes").OK()

	login := func(b *sessiontest.Browser, page string) {
		t.Helper()
		callback, err := url.Parse(b.HTTP("GET /auth/google").Status(302).Headers.Get("Location"))
		if err != nil {
			t.Fatal(err)
		}
		b.HTTP("GET "+callback.RequestURI()).Status(302).Header("Location", "http://localhost:8080"+page)
	}

	eva := social.Profile{ID: "42", Name: "Eva", Email: "eva@example.com", EmailVerified: true}
	fake.Login(social.Google, eva)
	first := sessiontest.NewBrowser(c)
	login(first, "/home")
	first.HTTP("GET /me").OK().JSON("name", "Eva").JSON("id", 1)

	// The ID at the provider is what counts, not the address.
	eva.Email, eva.EmailVerified = "new@example.com", false
	fake.Login(social.Google, eva)
	second := sessiontest.NewBrowser(c)
	login(second, "/home")
	second.HTTP("GET /me").OK().JSON("id", 1)

	// The address of an account that has a password does not log in to it.
	c.HTTP("POST /register", origotest.JSON(users.RegisterInput{Name: "Bob", Email: "bob@example.com", Password: password})).OK()
	fake.Login(social.Google, social.Profile{ID: "43", Email: "bob@example.com", EmailVerified: true})
	other := sessiontest.NewBrowser(c)
	login(other, "/login?error=email_taken")
	fake.Login(social.Google, social.Profile{ID: "44", Email: "ana@example.com"})
	login(other, "/login?error=email_not_verified")
	fake.Deny(social.Google)
	login(other, "/login?error=canceled")
	other.HTTP("GET /me").Status(401)

	// Nobody knows a password of the account Google made.
	c.HTTP("POST /login", origotest.JSON(users.LoginInput{Email: "eva@example.com", Password: "x"})).Status(422)
}
