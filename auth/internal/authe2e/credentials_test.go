package authe2e_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/auth"
	"github.com/go-origo/origo/core"
	db "github.com/go-origo/origo/database"
	"github.com/go-origo/origo/database/model"
	"github.com/go-origo/origo/hash"
	origotest "github.com/go-origo/origo/testing"

	"github.com/go-origo/origo/auth/internal/authe2e/app"
	"github.com/go-origo/origo/auth/internal/authe2e/models"
	"github.com/go-origo/origo/auth/internal/authe2e/users"
)

func TestRememberTokenLeavesUpdatedAt(t *testing.T) {
	clock := origotest.FreezeTime(time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC))
	e := start(t, setup{options: []origotest.Option{origotest.WithClock(clock)}})
	old := e.reload(e.ana)
	clock.Travel(time.Hour)
	edited := old
	e.db(func(ctx context.Context) error { return model.Update(ctx, &edited, db.Values{"name": "Anna"}) })
	want := e.reload(e.ana).UpdatedAt
	if want.Equal(old.UpdatedAt) {
		t.Fatal("the edit did not set updated_at")
	}
	clock.Travel(time.Hour)
	for _, u := range []models.User{old, {ID: old.ID}} {
		e.db(func(ctx context.Context) error {
			return auth.ModelUsers[models.User]{}.UpdateRememberToken(ctx, &u, "token")
		})
		if got := e.reload(e.ana); !got.UpdatedAt.Equal(want) || got.AuthRememberToken() != "token" || got.Name != "Anna" {
			t.Errorf("user = %+v, want updated_at %v", got, want)
		}
	}
}

// The time of a refused login must not tell an account whose password column holds a
// marker, such as "!", from one that does not exist.
func TestUnreadableHashTakesAsLong(t *testing.T) {
	const cost = 10
	clock := origotest.FreezeTime(time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC))
	e := start(t, setup{
		configure: func(c *origo.Config, _ *auth.Config) { origo.Section[hash.Config](c).Bcrypt.Cost = cost },
		options:   []origotest.Option{origotest.WithClock(clock)},
	})
	fastest := func(login string) time.Duration {
		best := time.Hour
		clock.Travel(time.Minute) // past the login limit
		for range 3 {
			e.db(func(ctx context.Context) error {
				began := time.Now()
				user, err := auth.Validate[models.User](ctx, login, "wrong")
				if user != nil {
					t.Error("a wrong password logged in")
				}
				best = min(best, time.Since(began))
				return err
			})
		}
		return best
	}
	h, err := bcrypt.GenerateFromPassword([]byte(password), cost)
	if err != nil {
		t.Fatal(err)
	}
	e.db(func(ctx context.Context) error { return model.Update(ctx, &e.ana, db.Values{"password": string(h)}) })
	wrong := fastest("ana@example.com")
	for _, stored := range []string{"", "!", "$2a$"} {
		e.db(func(ctx context.Context) error { return model.Update(ctx, &e.bob, db.Values{"password": stored}) })
		if got := fastest("bob@example.com"); got < wrong/3 {
			t.Errorf("password column %q: %v, a wrong password: %v", stored, got, wrong)
		}
	}
}

// Another value the app encrypted with HASH_KEY is not a remember cookie.
func TestRememberCookieIsBoundToItsName(t *testing.T) {
	e := start(t, setup{})
	e.browser().login(true).send("GET /me").OK()
	ana := e.reload(e.ana)
	plain, err := json.Marshal(map[string]any{"id": "1", "token": ana.AuthRememberToken(), "expires": time.Now().Add(time.Hour).Unix(), "fingerprint": fingerprint(ana.Password)})
	if err != nil {
		t.Fatal(err)
	}
	for prefix, status := range map[string]int{"": 401, "other|": 401, "remember_web|": 200} {
		var sealed []byte
		e.db(func(ctx context.Context) (err error) {
			sealed, err = hash.Encrypt(ctx, append([]byte(prefix), plain...))
			return err
		})
		e.HTTP("GET /me", origotest.Cookie(&http.Cookie{Name: rememberCookie, Value: base64.RawURLEncoding.EncodeToString(sealed)})).Status(status)
	}
}

// racingUsers runs race, as another request, before or after the password is written.
type racingUsers struct {
	auth.ModelUsers[models.User]
	before, after func(context.Context) error
}

func (u *racingUsers) UpdatePassword(ctx context.Context, user *models.User, hash string) (bool, error) {
	if u.before != nil {
		if err := u.before(ctx); err != nil {
			return false, err
		}
	}
	updated, err := u.ModelUsers.UpdatePassword(ctx, user, hash)
	if err == nil && u.after != nil {
		err = u.after(ctx)
	}
	return updated, err
}

// A password change that commits while a login renews the hash, or while another change
// runs, is not undone, and nobody stays logged in with the password it replaced.
func TestConcurrentPasswordChange(t *testing.T) {
	const reset = "the new password"
	for _, when := range []string{"before", "after"} {
		for _, what := range []string{"login", "change"} {
			t.Run(what+" "+when, func(t *testing.T) {
				store := &racingUsers{}
				e := start(t, setup{configure: func(_ *origo.Config, c *auth.Config) { c.Users = store }})
				race := func(ctx context.Context) error {
					h, err := hash.Make(ctx, reset)
					if err != nil {
						return err
					}
					other := e.ana
					return model.Update(ctx, &other, db.Values{"password": h})
				}
				b := e.browser()
				if what == "change" {
					b.login(true)
				} else {
					e.db(func(ctx context.Context) error {
						h, err := oldHash()
						if err != nil {
							return err
						}
						return model.Update(ctx, &e.ana, db.Values{"password": h})
					})
				}
				if when == "before" {
					store.before = race
				} else {
					store.after = race
				}
				if what == "change" {
					b.post("PUT /password", users.UpdatePasswordInput{CurrentPassword: password, Password: "battery staple"}).Status(401)
				} else {
					b.post("POST /login", users.LoginInput{Email: "ana@example.com", Password: password, Remember: true}).Status(422)
				}
				store.before, store.after = nil, nil
				b.send("GET /me").Status(401)
				b.forgetSession().send("GET /me").Status(401)
				b.post("POST /login", users.LoginInput{Email: "ana@example.com", Password: reset}).OK()
			})
		}
	}
}

// suspendingUsers turns Bob away once he is suspended: here as soon as his password is
// written.
type suspendingUsers struct {
	auth.ModelUsers[models.User]
	suspended atomic.Bool
}

func (u *suspendingUsers) Find(ctx context.Context, id string) (*models.User, error) {
	suspended := u.suspended.Load() // first: a test that saw the query knows that this is done
	user, err := u.ModelUsers.Find(ctx, id)
	if err == nil && user != nil && user.Name == "Bob" && suspended {
		return nil, auth.ErrUserNotFound
	}
	return user, err
}

func (u *suspendingUsers) UpdatePassword(ctx context.Context, user *models.User, hash string) (bool, error) {
	updated, err := u.ModelUsers.UpdatePassword(ctx, user, hash)
	u.suspended.Store(true)
	return updated, err
}

// A user who is gone right after their password was written is logged out, or not logged in.
func TestUserGoneAfterPasswordWrite(t *testing.T) {
	store := &suspendingUsers{}
	e := start(t, setup{configure: func(_ *origo.Config, c *auth.Config) { c.Users = store }})
	in := users.LoginInput{Email: "bob@example.com", Password: password, Remember: true}
	b := e.browser()
	b.post("POST /login", in).OK()
	b.post("PUT /password", users.UpdatePasswordInput{CurrentPassword: password, Password: "battery staple"}).OK()
	if b.has(rememberCookie) {
		t.Error("the user kept the remember cookie")
	}
	b.send("GET /me").Status(401)

	e.db(func(ctx context.Context) error {
		h, err := oldHash()
		if err != nil {
			return err
		}
		return model.Update(ctx, &e.bob, db.Values{"password": h})
	})
	store.suspended.Store(false)
	b = e.browser()
	b.post("POST /login", in).Status(422).Field("email", failed)
	store.suspended.Store(false)
	b.send("GET /me").Status(401)
}

// Two logins that renew the hash at once both succeed.
func TestConcurrentRehash(t *testing.T) {
	store := &racingUsers{}
	e := start(t, setup{configure: func(_ *origo.Config, c *auth.Config) { c.Users = store }})
	e.db(func(ctx context.Context) error {
		h, err := oldHash()
		if err != nil {
			return err
		}
		return model.Update(ctx, &e.ana, db.Values{"password": h})
	})
	store.before = func(ctx context.Context) error {
		h, err := hash.Make(ctx, password)
		if err != nil {
			return err
		}
		other := e.ana
		return model.Update(ctx, &other, db.Values{"password": h})
	}
	b := e.browser().login(false)
	store.before = nil
	b.send("GET /me").OK()
}

// Bob logs in where Ana chose to be remembered: she must not come back after him.
func TestLoginWithoutRememberForgetsTheOtherUser(t *testing.T) {
	e := start(t, setup{})
	b := e.browser().login(true)
	b.post("POST /login", users.LoginInput{Email: "bob@example.com", Password: password}).OK()
	if b.has(rememberCookie) {
		t.Error("Ana's remember cookie is still there")
	}
	b.send("GET /me").OK().JSON("name", "Bob")
	b.forgetSession().send("GET /me").Status(401)
}

func TestLoginNil(t *testing.T) {
	var got error
	e := start(t, setup{routes: func(a *app.App) {
		a.Public().HTTP("POST /login-nil").Command(func(ctx context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
			got = auth.Login[models.User](ctx, nil, true)
			return core.NoOutput{}, nil
		})
	}})
	e.HTTP("POST /login-nil").OK()
	if got == nil || got.Error() != "auth: Login needs a user, not nil" {
		t.Errorf("err = %v", got)
	}
}
