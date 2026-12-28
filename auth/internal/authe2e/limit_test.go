package authe2e_test

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/auth"
	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/database/model"
	origotest "github.com/go-origo/origo/testing"

	"github.com/go-origo/origo/auth/internal/authe2e/app"
	"github.com/go-origo/origo/auth/internal/authe2e/models"
	"github.com/go-origo/origo/auth/internal/authe2e/users"
)

func validateRoute(a *app.App) {
	a.Public().HTTP("POST /validate").Command(func(ctx context.Context, in users.LoginInput) (bool, core.NoErrors) {
		user, err := auth.Validate[models.User](ctx, in.Email, in.Password)
		return user != nil, err
	})
}

// Whoever owns an account whose login folds to the same key can't clear the count of
// another one.
func TestSimilarLoginKeepsTheCount(t *testing.T) {
	for _, twin := range []string{"ána@example.com", "ANA@example.com"} {
		for _, route := range []string{"POST /login", "POST /validate"} {
			t.Run(twin+" "+route, func(t *testing.T) {
				clock := origotest.FreezeTime(time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC))
				var throttled []auth.LoginThrottled
				e := start(t, setup{options: []origotest.Option{origotest.WithClock(clock)}, routes: func(a *app.App) {
					validateRoute(a)
					a.On(auth.Event[auth.LoginThrottled]()).Command(func(_ context.Context, ev auth.LoginThrottled) (core.NoOutput, core.NoErrors) {
						throttled = append(throttled, ev)
						return core.NoOutput{}, nil
					})
				}})
				e.db(func(ctx context.Context) error {
					return model.Create(ctx, &models.User{Name: "Twin", Email: twin, Password: e.ana.Password})
				})
				try := func(email, pw string) *origotest.Result {
					return e.HTTP(route, origotest.JSON(users.LoginInput{Email: email, Password: pw}))
				}
				checked := 0
				for range 5 {
					for range 4 {
						if try("ana@example.com", "wrong").StatusCode != http.StatusTooManyRequests {
							checked++
						}
					}
					try(twin, password).OK()
				}
				if checked != 5 {
					t.Errorf("%d wrong passwords were checked, want 5", checked)
				}
				try("ana@example.com", password).Status(429).Code("too_many_attempts").
					Field("email", "Too many login attempts. Please try again in 12 seconds.").Header("Retry-After", "12")
				if want := (auth.LoginThrottled{Login: "ana@example.com", IP: "192.0.2.1", RetryAfter: 12 * time.Second}); !slices.Contains(throttled, want) {
					t.Errorf("events = %+v", throttled)
				}
				clock.Travel(12 * time.Second)
				try("ana@example.com", password).OK()
				for range 5 { // the login cleared the count
					if try("ana@example.com", "wrong").StatusCode == http.StatusTooManyRequests {
						t.Fatal("the login kept the count")
					}
				}
			})
		}
	}
}

// foldingUsers finds a login in any case, as a case-insensitive column does.
type foldingUsers struct{ auth.ModelUsers[models.User] }

func (u foldingUsers) FindForLogin(ctx context.Context, login string) (*models.User, error) {
	return u.ModelUsers.FindForLogin(ctx, strings.ToLower(login))
}

// The count of an account does not show in the headers, or two spellings of a login would
// tell whether it exists.
func TestLimitDoesNotTellAccounts(t *testing.T) {
	clock := origotest.FreezeTime(time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC))
	e := start(t, setup{options: []origotest.Option{origotest.WithClock(clock)}, configure: func(_ *origo.Config, c *auth.Config) {
		c.Users = foldingUsers{}
	}})
	quota := func(name string) (got []string) {
		for _, login := range []string{name, strings.ToUpper(name), name, strings.ToUpper(name), name, name} {
			r := e.HTTP("POST /login", origotest.JSON(users.LoginInput{Email: login + "@example.com", Password: "wrong"}))
			got = append(got, http.StatusText(r.StatusCode), r.Headers.Get("X-RateLimit-Remaining"), r.Headers.Get("X-RateLimit-Reset"), r.Headers.Get("Retry-After"))
		}
		return got
	}
	known, unknown := quota("ana"), quota("nobody")
	if !slices.Equal(known, unknown) {
		t.Errorf("the answers tell accounts apart:\n%q\n%q", known, unknown)
	}
	if want := []string{"Unprocessable Entity", "4"}; !slices.Equal(known[:2], want) {
		t.Errorf("first answer = %q", known[:4])
	}
}
