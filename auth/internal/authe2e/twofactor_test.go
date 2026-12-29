package authe2e_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/auth"
	"github.com/go-origo/origo/auth/authtest"
	"github.com/go-origo/origo/core"
	db "github.com/go-origo/origo/database"
	"github.com/go-origo/origo/database/dbtest"
	"github.com/go-origo/origo/database/migrate"
	"github.com/go-origo/origo/database/model"
	"github.com/go-origo/origo/database/schema"
	"github.com/go-origo/origo/hash"
	"github.com/go-origo/origo/session/sessiontest"
	origotest "github.com/go-origo/origo/testing"
	"github.com/go-origo/origo/web"

	"github.com/go-origo/origo/auth/internal/authe2e/migrations"
	"github.com/go-origo/origo/auth/internal/authe2e/models"
	"github.com/go-origo/origo/auth/internal/authe2e/users"
)

const badCode = "The provided two-factor authentication code was invalid."

// Member is the user of an app with two-factor authentication.
type Member struct {
	ID            int64                      `json:"id"`
	Name          string                     `json:"name"`
	Email         string                     `json:"email"`
	Password      string                     `json:"-"`
	RememberToken *string                    `json:"-"`
	TwoFactor     *auth.TwoFactorCredentials `json:"-"`
	CreatedAt     time.Time                  `json:"created_at"`
	UpdatedAt     time.Time                  `json:"updated_at"`
}

func (Member) TableName() string                                  { return "users" }
func (m Member) AuthIdentifier() string                           { return strconv.FormatInt(m.ID, 10) }
func (m Member) AuthPassword() string                             { return m.Password }
func (m Member) TwoFactorCredentials() *auth.TwoFactorCredentials { return m.TwoFactor }
func (m Member) TwoFactorAccount() string                         { return m.Email }
func (m Member) AuthRememberToken() string {
	if m.RememberToken == nil {
		return ""
	}
	return *m.RememberToken
}

type memberApp struct {
	core.Core[memberApp]
	auth.Auth[memberApp, Member]
	Migrations
}

type Migrations = migrate.Commands[memberApp]

type codeInput struct {
	Code string `json:"code"`
}

type emailInput struct {
	Email    string `json:"email"`
	Remember bool   `json:"remember"`
}

type tokenInput struct {
	users.LoginInput
	Code string `json:"code"`
}

// issueToken gives a mobile app a token, so it has to ask for the code itself.
func issueToken(ctx context.Context, in tokenInput) (string, core.NoErrors) {
	user, err := auth.Validate[Member](ctx, in.Email, in.Password)
	if err != nil {
		return "", err
	}
	if user == nil {
		return "wrong", nil
	}
	if auth.HasTwoFactor(user) {
		if in.Code == "" {
			return "code required", nil
		}
		if _, err := auth.VerifyTwoFactor(ctx, user, in.Code); err != nil {
			return "", err
		}
	}
	return "token", nil
}

func nothing(f func(context.Context) error) func(context.Context, core.NoInput) (core.NoOutput, core.NoErrors) {
	return func(ctx context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
		err := f(ctx)
		return core.NoOutput{}, err
	}
}

func withCode(f func(context.Context, string) error) func(context.Context, codeInput) (core.NoOutput, core.NoErrors) {
	return func(ctx context.Context, in codeInput) (core.NoOutput, core.NoErrors) {
		err := f(ctx, in.Code)
		return core.NoOutput{}, err
	}
}

func loginAs(login func(context.Context, *Member, bool) error) func(context.Context, emailInput) (core.NoOutput, core.NoErrors) {
	return func(ctx context.Context, in emailInput) (core.NoOutput, core.NoErrors) {
		user, err := auth.ModelUsers[Member]{}.FindForLogin(ctx, in.Email)
		if err != nil {
			return core.NoOutput{}, err
		}
		err = login(ctx, user, in.Remember)
		return core.NoOutput{}, err
	}
}

func memberRoutes(a *memberApp) {
	guest := a.Public().Branch()
	guest.HTTP("POST /login").Command(func(ctx context.Context, in users.LoginInput) (core.NoOutput, core.NoErrors) {
		err := auth.Attempt(ctx, in.Email, in.Password, in.Remember)
		return core.NoOutput{}, err
	})
	guest.HTTP("POST /login-directly").Command(loginAs(auth.Login[Member]))
	guest.HTTP("POST /login-after-reset").Command(loginAs(auth.LoginWithTwoFactor[Member]))
	guest.HTTP("POST /tokens").Command(issueToken)
	guest.HTTP("POST /two-factor/challenge").Command(withCode(auth.CompleteTwoFactorChallenge))
	a.HTTP("GET /me").Command(func(_ context.Context, in struct {
		User Member `ext:"auth"`
	}) (string, core.NoErrors) {
		return in.User.Name, nil
	})
	in := a.WithAuth().Branch()
	in.HTTP("POST /logout").Command(nothing(auth.Logout))
	in.HTTP("POST /two-factor").Command(func(ctx context.Context, _ core.NoInput) (string, core.NoErrors) {
		if err := auth.EnableTwoFactor(ctx); err != nil {
			return "", err
		}
		setup, err := auth.PendingTwoFactorSetup(ctx)
		if err != nil || setup == nil {
			return "", err
		}
		return setup.Secret(), nil
	})
	in.HTTP("POST /two-factor/confirm").Command(withCode(auth.ConfirmTwoFactor))
	in.HTTP("POST /two-factor/recovery-codes").Command(nothing(auth.RegenerateRecoveryCodes))
	in.HTTP("DELETE /two-factor").Command(nothing(auth.DisableTwoFactor))
}

type memberEnv struct {
	*origotest.Client
	t     *testing.T
	d     *dbtest.DB
	clock *origotest.Clock
	ana   Member
}

// startMembers starts the app with Ana, who has two-factor authentication if enrolled.
func startMembers(t *testing.T, enrolled bool, users any, routes func(*memberApp)) *memberEnv {
	t.Helper()
	e := &memberEnv{t: t, clock: origotest.FreezeTime(time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC))}
	base := options(setup{})
	all := append(slices.Clone(migrations.All), migrate.Migration{Name: "2026_12_28_100000_add_two_factor", Run: func(ctx context.Context) error {
		return schema.Table(ctx, "users", func(t *schema.Blueprint) { t.Text("two_factor").Nullable() })
	}})
	o := origo.Options[memberApp]{
		App: memberApp{Migrations: migrate.New[memberApp](migrate.Options{Migrations: all})}, Config: base.Config, Env: base.Env,
		Configure: func(cfg *origo.Config, env *origo.Env) {
			base.Configure(cfg, env)
			origo.Section[db.Config](cfg).Models = []db.Model{model.Of[Member](), model.Of[models.Post]()}
			c := origo.Section[auth.Config](cfg)
			c.Guard, c.Users = nil, users
		},
		Routes: func(a *memberApp) {
			memberRoutes(a)
			if routes != nil {
				routes(a)
			}
		},
	}
	o, e.d = dbtest.Isolate(t, o)
	e.Client = origotest.New(t, o, origotest.WithClock(e.clock))
	e.CLI("migrate", "--yes").OK()
	e.db(func(ctx context.Context) error {
		h, err := hash.Make(ctx, password)
		if err != nil {
			return err
		}
		e.ana = Member{Name: "Ana", Email: "ana@example.com", Password: h}
		if enrolled {
			if e.ana.TwoFactor, err = auth.GenerateTwoFactorCredentials(ctx); err != nil {
				return err
			}
		}
		return model.Create(ctx, &e.ana)
	})
	return e
}

func (e *memberEnv) db(f func(context.Context) error) {
	e.t.Helper()
	if err := e.d.Setup(f); err != nil {
		e.t.Fatal(err)
	}
}

func (e *memberEnv) reload() Member {
	e.t.Helper()
	var m Member
	e.db(func(ctx context.Context) (err error) { m, err = model.Find[Member](ctx, e.ana.ID); return })
	return m
}

// code is what Ana's app shows now.
func (e *memberEnv) code() (code string) {
	e.t.Helper()
	e.db(func(ctx context.Context) (err error) { code, err = e.ana.TwoFactor.CurrentCode(ctx); return })
	return code
}

func (e *memberEnv) recoveryCodes() (codes []string) {
	e.t.Helper()
	e.db(func(ctx context.Context) (err error) {
		codes, err = e.reloadIn(ctx).TwoFactor.RecoveryCodes(ctx)
		return
	})
	return codes
}

func (e *memberEnv) reloadIn(ctx context.Context) Member {
	m, err := model.Find[Member](ctx, e.ana.ID)
	if err != nil {
		e.t.Error(err)
	}
	return m
}

type phone struct {
	*sessiontest.Browser
	e *memberEnv
}

func (e *memberEnv) phone() phone { return phone{sessiontest.NewBrowser(e.Client), e} }

func (b phone) post(target string, body any) *origotest.Result {
	b.e.t.Helper()
	return b.HTTP(target, origotest.JSON(body))
}

func (b phone) login(remember bool) *origotest.Result {
	b.e.t.Helper()
	return b.post("POST /login", users.LoginInput{Email: "ana@example.com", Password: password, Remember: remember}).OK()
}

func (b phone) challenged(remember bool) phone {
	b.e.t.Helper()
	b.login(remember).JSONEq(`{"two_factor":true}`)
	return b
}

func (b phone) enter(code string) *origotest.Result {
	b.e.t.Helper()
	return b.post("POST /two-factor/challenge", codeInput{code})
}

// remembered sends only the remember cookie, as a browser whose session expired.
func (b phone) remembered() *origotest.Result {
	b.e.t.Helper()
	c := b.Cookie(rememberCookie)
	if c == nil {
		b.e.t.Fatal("no remember cookie")
	}
	return b.e.HTTP("GET /me", origotest.Cookie(&http.Cookie{Name: c.Name, Value: c.Value}))
}

// Turning two-factor authentication on or off ends the other logins, and those from before
// it never come back.
func TestTwoFactorEndsOtherLogins(t *testing.T) {
	e := startMembers(t, false, nil, nil)
	laptop, other := e.phone(), e.phone()
	other.login(true)
	laptop.login(true)
	before := e.reload()

	var secret string
	laptop.HTTP("POST /two-factor").OK().Decode(&secret)
	laptop.HTTP("GET /me").OK()
	other.HTTP("GET /me").OK() // a pending setup changes nothing
	laptop.post("POST /two-factor/confirm", codeInput{authtest.TwoFactorCode(t, secret, e.clock.Now())}).OK()
	enabled := e.reload()
	if !auth.HasTwoFactor(&enabled) || !enabled.UpdatedAt.Equal(before.UpdatedAt) {
		t.Errorf("user = %+v", enabled)
	}
	if v, _ := enabled.TwoFactor.Value(); strings.Contains(v.(string), secret) {
		t.Errorf("the column shows the secret: %v", v)
	}
	laptop.HTTP("GET /me").OK()
	laptop.remembered().OK()
	other.HTTP("GET /me").Status(401)
	other.remembered().Status(401)

	kept := e.phone().challenged(true)
	kept.enter(e.recoveryCodes()[0]).OK()
	laptop.HTTP("POST /two-factor/recovery-codes").OK()
	kept.HTTP("GET /me").OK() // using and renewing codes ends nothing
	kept.remembered().OK()
	if codes := e.recoveryCodes(); len(codes) != 8 {
		t.Errorf("recovery codes = %q", codes)
	}

	laptop.HTTP("DELETE /two-factor").OK()
	if off := e.reload(); auth.HasTwoFactor(&off) || !off.UpdatedAt.Equal(before.UpdatedAt) {
		t.Errorf("user = %+v", off)
	}
	laptop.HTTP("GET /me").OK()
	laptop.remembered().OK()
	kept.HTTP("GET /me").Status(401)
	kept.remembered().Status(401)
	laptop.HTTP("POST /logout").OK()
	// The remember token is another one now; even with the old one the cookie is worth nothing.
	e.db(func(ctx context.Context) error {
		m := e.reloadIn(ctx)
		start, _, ok := strings.Cut(m.AuthRememberToken(), ":")
		if !ok || start == "" || m.AuthRememberToken() == before.AuthRememberToken() {
			t.Errorf("remember token = %q", m.AuthRememberToken())
		}
		return nil
	})
	other.HTTP("GET /me").Status(401)
	other.remembered().Status(401)
	e.phone().login(false)
}

// That also closes the WebSocket connections of all their sessions, as the package says.
func TestTwoFactorClosesConnections(t *testing.T) {
	var a *memberApp
	e := startMembers(t, false, nil, func(app *memberApp) { a = app })
	h, err := web.Handler(a)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(h)
	defer srv.Close()
	connect := func(b phone) wsConn {
		t.Helper()
		c := dial(t, srv, "Cookie: "+sessionCookie+"="+b.Cookie(sessionCookie).Value)
		c.call(t, "$methods", `{}`)
		return c
	}
	laptop, other := e.phone(), e.phone()
	laptop.login(false)
	other.login(false)
	mine, theirs := connect(laptop), connect(other)
	var secret string
	laptop.HTTP("POST /two-factor").OK().Decode(&secret)
	laptop.post("POST /two-factor/confirm", codeInput{authtest.TwoFactorCode(t, secret, e.clock.Now())}).OK()
	mine.expectRevoked(t)
	theirs.expectRevoked(t)

	mine = connect(laptop)
	laptop.HTTP("DELETE /two-factor").OK()
	mine.expectRevoked(t)
	laptop.HTTP("GET /me").OK()
}

// A logout that read the user before the authenticator was removed must not undo that.
func TestLateLogoutKeepsTheGeneration(t *testing.T) {
	e := startMembers(t, true, nil, nil)
	b := e.phone().challenged(true)
	b.enter(e.code()).OK()
	stale := e.reload()
	b.HTTP("DELETE /two-factor").OK()
	want := e.reload().AuthRememberToken()
	e.db(func(ctx context.Context) error {
		return auth.ModelUsers[Member]{}.UpdateRememberToken(ctx, &stale, "late")
	})
	if got := e.reload().AuthRememberToken(); got != want {
		t.Errorf("remember token = %q, want %q", got, want)
	}
}

func TestTwoFactorCodeWorksOnce(t *testing.T) {
	e := startMembers(t, true, nil, nil)
	b := e.phone().challenged(false)
	b.enter("000000").Status(422).Field("code", badCode)
	b.enter("").Status(422)
	b.HTTP("GET /me").Status(401)
	code := e.code()
	b.enter(code).OK()
	b.HTTP("GET /me").OK()

	b = e.phone().challenged(false)
	b.enter(code).Status(422).Field("code", badCode)
	e.clock.Travel(30 * time.Second)
	b.enter(code).Status(422) // one step late would be fine, but it was used
	late := e.code()
	e.clock.Travel(59 * time.Second)
	b.enter(late).OK()

	e.clock.Travel(time.Hour)
	b = e.phone().challenged(false)
	old := e.code()
	e.clock.Travel(time.Minute)
	b.enter(old).Status(422) // two steps late
	e.clock.Travel(30 * time.Second)
	early := e.code()
	e.clock.Travel(-30 * time.Second)
	b.enter(early).OK()
}

// The first step of a login may renew the stored hash, which the challenge then has to fit.
func TestTwoFactorLoginRenewsTheHash(t *testing.T) {
	e := startMembers(t, true, nil, nil)
	old, err := oldHash()
	if err != nil {
		t.Fatal(err)
	}
	e.db(func(ctx context.Context) error {
		m := e.reloadIn(ctx)
		return model.Update(ctx, &m, db.Values{"password": old})
	})
	b := e.phone().challenged(false)
	if e.reload().Password == old {
		t.Error("the login did not renew the hash")
	}
	b.enter(e.code()).OK()
	b.HTTP("GET /me").OK()
}

func TestTwoFactorChallengeEnds(t *testing.T) {
	e := startMembers(t, true, nil, nil)
	const expired = "Your login has expired. Please log in again."
	refused := func(b phone) {
		t.Helper()
		r := b.enter(e.recoveryCodes()[0]).Status(401).Code("unauthenticated")
		if r.Err.Message != expired {
			t.Errorf("message = %q", r.Err.Message)
		}
	}
	b := e.phone().challenged(false)
	e.clock.Travel(10 * time.Minute)
	refused(b)
	e.clock.Travel(-time.Minute)
	refused(b) // it was removed

	b = e.phone().challenged(false)
	e.clock.Travel(10*time.Minute - time.Second)
	b.enter(e.recoveryCodes()[0]).OK()

	changed := e.phone().challenged(false)
	e.db(func(ctx context.Context) error {
		h, err := hash.Make(ctx, password)
		if err != nil {
			return err
		}
		m := e.reloadIn(ctx)
		return model.Update(ctx, &m, db.Values{"password": h})
	})
	refused(changed)

	// A login without a code ends the challenge, and a challenge ends the login before it.
	b = e.phone().challenged(false)
	b.post("POST /login-directly", emailInput{Email: "ana@example.com"}).OK()
	b.HTTP("GET /me").OK()
	refused(b)
	b.post("POST /login-directly", emailInput{Email: "ana@example.com", Remember: true}).OK()
	b.post("POST /login-after-reset", emailInput{Email: "ana@example.com", Remember: true}).OK().JSONEq(`{"two_factor":true}`)
	b.HTTP("GET /me").Status(401)
	if b.Cookie(rememberCookie) != nil {
		t.Error("the remember cookie is still there")
	}
	b.enter(e.recoveryCodes()[0]).OK()
	b.HTTP("GET /me").OK()
	b.remembered().OK()
}

func TestTwoFactorIsThrottled(t *testing.T) {
	var events []string
	record := func(name string) { events = append(events, name) }
	e := startMembers(t, true, nil, func(a *memberApp) {
		a.ON(auth.Event[auth.TwoFactorFailed[Member]]()).Command(func(_ context.Context, ev auth.TwoFactorFailed[Member]) (core.NoOutput, core.NoErrors) {
			record("failed " + ev.User.Name)
			return core.NoOutput{}, nil
		})
		a.ON(auth.Event[auth.TwoFactorThrottled[Member]]()).Command(func(_ context.Context, ev auth.TwoFactorThrottled[Member]) (core.NoOutput, core.NoErrors) {
			record("throttled " + ev.RetryAfter.String())
			return core.NoOutput{}, nil
		})
		a.ON(auth.Event[auth.RecoveryCodeUsed[Member]]()).Command(func(_ context.Context, ev auth.RecoveryCodeUsed[Member]) (core.NoOutput, core.NoErrors) {
			if ev.Remaining != 7 {
				t.Errorf("remaining = %d", ev.Remaining)
			}
			record("recovery code")
			return core.NoOutput{}, nil
		})
	})
	b, tokens := e.phone().challenged(false), tokenInput{LoginInput: users.LoginInput{Email: "ana@example.com", Password: password}, Code: "000000"}
	for range 3 {
		b.enter("000000").Status(422)
	}
	for range 2 {
		e.HTTP("POST /tokens", origotest.JSON(tokens)).Status(422).Field("code", badCode)
	}
	const wait = "Too many attempts. Please try again in 12 seconds."
	b.enter(e.code()).Status(429).Code("too_many_attempts").Field("code", wait).Header("Retry-After", "12")
	e.phone().challenged(false).enter(e.code()).Status(429) // a new login gives no more
	tokens.Code = e.code()
	e.HTTP("POST /tokens", origotest.JSON(tokens)).Status(429)
	e.clock.Travel(12 * time.Second)
	b.enter(" " + strings.ToUpper(strings.ReplaceAll(e.recoveryCodes()[0], "-", " "))).OK()
	want := []string{"failed Ana", "failed Ana", "failed Ana", "failed Ana", "failed Ana", "throttled 12s", "throttled 12s", "throttled 12s", "recovery code"}
	if !slices.Equal(events, want) {
		t.Errorf("events = %q", events)
	}
}

// Someone with the password who keeps trying gets about a hundred codes a day, and the owner
// has attempts again with a new password.
func TestCodesHaveADailyLimit(t *testing.T) {
	e := startMembers(t, true, nil, nil)
	limited := func(user Member) (yes bool) {
		e.db(func(ctx context.Context) error {
			_, err := auth.VerifyTwoFactor(ctx, &user, "000000")
			failure, ok := errors.AsType[*core.Error](err)
			if !ok {
				t.Fatalf("a wrong code = %v", err)
			}
			yes = failure.Category == core.CategoryLimited
			return nil
		})
		return yes
	}
	checked := 0
	for range 6 * 60 { // six hours
		for !limited(e.ana) {
			checked++
		}
		e.clock.Travel(time.Minute)
	}
	if checked < 100 || checked > 130 {
		t.Errorf("checked %d codes in six hours", checked)
	}
	changed := e.ana
	changed.Password = "another hash"
	for !limited(e.ana) {
	}
	if limited(changed) {
		t.Error("a new password does not give new attempts")
	}
}

func TestTokenLoginVerifiesTheCode(t *testing.T) {
	e := startMembers(t, true, nil, nil)
	in := tokenInput{LoginInput: users.LoginInput{Email: "ana@example.com", Password: password}}
	send := func() *origotest.Result { t.Helper(); return e.HTTP("POST /tokens", origotest.JSON(in)) }
	send().OK().JSONEq(`"code required"`)
	in.Code = e.code()
	send().OK().JSONEq(`"token"`)
	send().Status(422).Field("code", badCode)
	in.Code = e.recoveryCodes()[7]
	send().OK().JSONEq(`"token"`)
}

// Of many requests with the same code one logs in.
func TestConcurrentTwoFactorCodes(t *testing.T) {
	for _, name := range []string{"app", "recovery"} {
		e := startMembers(t, true, nil, nil)
		code := e.code()
		if name == "recovery" {
			code = e.recoveryCodes()[0]
		}
		var browsers []phone
		for range 4 {
			browsers = append(browsers, e.phone().challenged(false))
		}
		var ok atomic.Int32
		var wg sync.WaitGroup
		for _, b := range browsers {
			wg.Go(func() {
				switch r := b.enter(code); r.StatusCode {
				case 200, 204:
					ok.Add(1)
				case 422:
				default:
					t.Errorf("%s: status %d: %s", name, r.StatusCode, r.Body)
				}
			})
		}
		wg.Wait()
		if ok.Load() != 1 {
			t.Errorf("%s: %d logins with one code", name, ok.Load())
		}
	}
}

// racingMembers runs race, as another request, before the credentials are written.
type racingMembers struct {
	auth.ModelUsers[Member]
	race func(context.Context) error
}

func (u *racingMembers) UpdateTwoFactor(ctx context.Context, user *Member, update auth.TwoFactorUpdate) (*Member, error) {
	if race := u.race; race != nil {
		u.race = nil
		if err := race(ctx); err != nil {
			return nil, err
		}
	}
	return u.ModelUsers.UpdateTwoFactor(ctx, user, update)
}

// A change that commits meanwhile is not undone.
func TestConcurrentTwoFactorChange(t *testing.T) {
	store := &racingMembers{}
	e := startMembers(t, true, store, nil)
	b := e.phone().challenged(false)
	b.enter(e.code()).OK()
	passwordChange := func(ctx context.Context) error {
		h, err := hash.Make(ctx, "the new password")
		if err != nil {
			return err
		}
		m := e.reloadIn(ctx)
		return model.Update(ctx, &m, db.Values{"password": h})
	}
	codeUse := func(ctx context.Context) error {
		m := e.reloadIn(ctx)
		codes, err := m.TwoFactor.RecoveryCodes(ctx)
		if err != nil {
			return err
		}
		_, err = auth.VerifyTwoFactor(ctx, &m, codes[0])
		return err
	}
	for _, target := range []string{"POST /two-factor/recovery-codes", "DELETE /two-factor"} {
		var before int
		e.db(func(ctx context.Context) error {
			codes, err := e.reloadIn(ctx).TwoFactor.RecoveryCodes(ctx)
			before = len(codes)
			return err
		})
		store.race = codeUse
		r := b.HTTP(target).Status(409).Code("two_factor_changed").Category(core.CategoryConflict)
		if r.Err.Message != "Your two-factor settings changed. Please try again." {
			t.Errorf("message = %q", r.Err.Message)
		}
		if n := len(e.recoveryCodes()); n != before-1 {
			t.Errorf("%s: %d recovery codes left of %d", target, n, before)
		}
	}
	late := e.phone().challenged(false)
	store.race = passwordChange
	late.enter(e.recoveryCodes()[0]).Status(422).Field("code", badCode)
	late.HTTP("GET /me").Status(401)

	gone := Member{ID: 99}
	e.db(func(ctx context.Context) error {
		if m, err := (auth.ModelUsers[Member]{}).UpdateTwoFactor(ctx, &gone, auth.TwoFactorUpdate{}); m != nil || err != nil {
			t.Errorf("UpdateTwoFactor of nobody = %v, %v", m, err)
		}
		return nil
	})
}

// A column that HASH_KEY does not open fails the call. It never lets the user in without a code.
func TestUnreadableTwoFactor(t *testing.T) {
	e := startMembers(t, true, nil, nil)
	b := e.phone()
	e.db(func(ctx context.Context) error {
		_, err := db.Table("users").Where(db.Eq("id", e.ana.ID)).Update(ctx, db.Values{"two_factor": "id.AAAA"})
		return err
	})
	b.challenged(false).enter("123456").Status(500)
	b.HTTP("GET /me").Status(401)
	e.db(func(ctx context.Context) error {
		m := e.reloadIn(ctx)
		if _, err := m.TwoFactor.CurrentCode(ctx); !errors.Is(err, hash.ErrDecrypt) {
			t.Errorf("CurrentCode = %v", err)
		}
		return nil
	})
}
