package authe2e_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/auth"
	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/database/model"
	origotest "github.com/go-origo/origo/testing"
	"github.com/go-origo/origo/web"
	"github.com/go-origo/origo/web/middleware"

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
					a.ON(auth.Event[auth.LoginThrottled]()).Command(func(_ context.Context, ev auth.LoginThrottled) (core.NoOutput, core.NoErrors) {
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

// LogoutOtherDevices and CurrentPassword count the wrong passwords of a user together.
func TestPasswordChecksAreThrottled(t *testing.T) {
	clock := origotest.FreezeTime(time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC))
	e := start(t, setup{options: []origotest.Option{origotest.WithClock(clock)}, configure: func(c *origo.Config, _ *auth.Config) {
		h := origo.Section[web.Config](c)
		h.Middleware = append(h.Middleware, middleware.RealIP(netip.MustParsePrefix("192.0.2.0/24")))
	}})
	a, b, bob := e.browser().login(false), e.browser().login(false), e.browser()
	bob.post("POST /login", users.LoginInput{Email: "bob@example.com", Password: password}).OK()
	others := func(b *browser, pw string, opts ...origotest.RequestOption) *origotest.Result {
		return b.send("POST /logout-others", append(opts, origotest.JSON(users.LogoutOthersInput{Password: pw}))...)
	}
	change := func(b *browser, current string, opts ...origotest.RequestOption) *origotest.Result {
		return b.send("PUT /password", append(opts, origotest.JSON(users.UpdatePasswordInput{CurrentPassword: current, Password: password}))...)
	}
	fill := func() {
		t.Helper()
		for range 3 {
			others(a, "wrong").Status(422).Field("password", "The provided password is incorrect.")
		}
		for range 2 {
			change(b, "wrong").Status(400).Field("current_password", "The password is incorrect.")
		}
	}
	fill()
	const wait = "Too many attempts. Please try again in 12 seconds."
	others(b, password).Status(429).Code("too_many_attempts").Category(core.CategoryLimited).Field("password", wait).Header("Retry-After", "12")
	change(a, password).Status(429).Code("too_many_attempts").Category(core.CategoryLimited).Field("current_password", wait).Header("Retry-After", "12")

	others(bob, password).OK()                                                         // another user counts apart
	change(a, "wrong", origotest.Header("X-Forwarded-For", "203.0.113.7")).Status(400) // so does another network
	e.browser().login(false)                                                           // and so do logins

	clock.Travel(12 * time.Second)
	change(a, password).OK()
	b = e.browser().login(false)
	fill() // the right password cleared the count

	clock.Travel(12 * time.Second)
	others(a, password).OK()
	b = e.browser().login(false)
	fill()

	// A caller with a token has no session, and the same limit.
	clock.Travel(time.Minute)
	for range 5 {
		e.HTTP("PUT /password", token(anaToken), origotest.JSON(users.UpdatePasswordInput{CurrentPassword: "wrong", Password: password})).Status(400)
	}
	others(a, password).Status(429)
	// Guests do not count.
	for range 6 {
		e.HTTP("PUT /password", origotest.JSON(users.UpdatePasswordInput{CurrentPassword: "wrong", Password: password})).Status(401)
	}
}

// A command that declares the answers of Attempt has them in the OpenAPI document.
func TestLoginDocumentsItsErrors(t *testing.T) {
	e := start(t, setup{})
	var doc struct {
		Paths map[string]map[string]struct {
			Responses map[string]struct {
				Headers map[string]any
				Content map[string]struct {
					Schema struct {
						Properties struct {
							Code struct{ Enum []string }
						}
					}
				}
			}
		}
	}
	if err := json.Unmarshal(e.HTTP("GET /openapi.json").OK().Body, &doc); err != nil {
		t.Fatal(err)
	}
	responses := doc.Paths["/login"]["post"].Responses
	for status, code := range map[string]string{"422": "invalid_input", "429": "too_many_attempts"} {
		if !slices.Contains(responses[status].Content["application/problem+json"].Schema.Properties.Code.Enum, code) {
			t.Errorf("%s = %+v", status, responses[status])
		}
	}
	for path, method := range map[string]string{"/login": "post", "/logout-others": "post", "/password": "put"} {
		if doc.Paths[path][method].Responses["429"].Headers["Retry-After"] == nil {
			t.Errorf("%s has no 429 with Retry-After", path)
		}
	}
	b := e.browser()
	in := users.LoginInput{Email: "ana@example.com", Password: "wrong"}
	for range 5 {
		b.post("POST /login", in).Status(422).Code("invalid_input").Field("email", failed)
	}
	b.post("POST /login", in).Status(429).Code("too_many_attempts")
}
