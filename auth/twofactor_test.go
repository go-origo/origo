package auth_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/auth"
	"github.com/go-origo/origo/auth/authtest"
	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/hash"
	"github.com/go-origo/origo/session/sessiontest"
	origotest "github.com/go-origo/origo/testing"
	"github.com/go-origo/origo/web"
)

// member is a user model with two-factor authentication.
type member struct {
	Email     string                     `json:"email"`
	Password  string                     `json:"-"`
	Remember  string                     `json:"-"`
	TwoFactor *auth.TwoFactorCredentials `json:"-"`
}

func (m member) AuthIdentifier() string                           { return m.Email }
func (m member) AuthPassword() string                             { return m.Password }
func (m member) AuthRememberToken() string                        { return m.Remember }
func (m member) TwoFactorCredentials() *auth.TwoFactorCredentials { return m.TwoFactor }
func (m member) TwoFactorAccount() string                         { return m.Email }

// members is an auth.Users with one member, and an auth.TwoFactorUpdater.
type members struct {
	mu  sync.Mutex
	ana member
}

func (s *members) Find(_ context.Context, id string) (*member, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if id != s.ana.Email {
		return nil, auth.ErrUserNotFound
	}
	m := s.ana
	return &m, nil
}

func (s *members) FindForLogin(ctx context.Context, login string) (*member, error) {
	return s.Find(ctx, login)
}
func (s *members) FindByEmail(ctx context.Context, email string) (*member, error) {
	return s.Find(ctx, email)
}
func (s *members) UpdatePassword(context.Context, *member, string) (bool, error) { return true, nil }
func (s *members) UpdateRememberToken(context.Context, *member, string) error    { return nil }

func (s *members) UpdateTwoFactor(_ context.Context, user *member, update auth.TwoFactorUpdate) (*member, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if user.Password != s.ana.Password || column(user.TwoFactor) != column(s.ana.TwoFactor) {
		return nil, nil
	}
	if s.ana.TwoFactor = update.Credentials(); update.IsDisable() {
		s.ana.Remember = update.RememberToken()
	}
	m := s.ana
	return &m, nil
}

func column(c *auth.TwoFactorCredentials) any {
	if c == nil {
		return nil
	}
	v, _ := c.Value()
	return v
}

type memberApp struct {
	core.Core[memberApp]
	auth.Auth[memberApp, member]
}

type codeInput struct {
	Code string `json:"code" validate:"required"`
}

type loginOutput struct {
	Next string `json:"next"`
}

type setupOutput struct {
	Secret string `json:"secret"`
	URL    string `json:"url"`
	QRCode string `json:"qr_code"`
}

func enableTwoFactor(ctx context.Context, _ core.NoInput) (setupOutput, core.NoErrors) {
	if err := auth.EnableTwoFactor(ctx); err != nil {
		return setupOutput{}, err
	}
	setup, err := auth.PendingTwoFactorSetup(ctx)
	if err != nil || setup == nil { // nil for a user who already has it
		return setupOutput{}, err
	}
	svg, err := setup.QRCodeSVG()
	return setupOutput{setup.Secret(), setup.OTPAuthURL(), svg}, err
}

func confirmTwoFactor(ctx context.Context, in codeInput) ([]string, core.NoErrors) {
	if err := auth.ConfirmTwoFactor(ctx, in.Code); err != nil {
		return nil, err
	}
	codes, err := auth.RecoveryCodes(ctx)
	return codes, err
}

func challenge(ctx context.Context, in codeInput) (core.NoOutput, core.NoErrors) {
	err := auth.CompleteTwoFactorChallenge(ctx, in.Code)
	return core.NoOutput{}, err
}

func twoFactorRoutes(a *memberApp) {
	a.Public().HTTP("POST /login").Command(func(ctx context.Context, in loginInput) (core.NoOutput, core.NoErrors) {
		err := auth.Attempt(ctx, in.Name, in.Password, false)
		return core.NoOutput{}, err
	})
	a.Public().HTTP("POST /typed-login").Command(func(ctx context.Context, in loginInput) (loginOutput, core.NoErrors) {
		err := auth.Attempt(ctx, in.Name, in.Password, false)
		if errors.Is(err, auth.ErrTwoFactorRequired) {
			return loginOutput{Next: "code"}, nil
		}
		return loginOutput{Next: "home"}, err
	})
	a.Public().HTTP("POST /two-factor/challenge").Command(challenge)
	a.HTTP("GET /me").Command(func(_ context.Context, in struct {
		User member `ext:"auth"`
	}) (member, core.NoErrors) {
		return in.User, nil
	})
	a.WithAuth().HTTP("POST /confirm-password").Command(confirm)
	secure := a.RequirePassword().Branch()
	secure.HTTP("POST /two-factor").Command(enableTwoFactor)
	secure.HTTP("POST /two-factor/confirm").Command(confirmTwoFactor)
	secure.HTTP("GET /two-factor/recovery-codes").Command(func(ctx context.Context, _ core.NoInput) ([]string, core.NoErrors) {
		codes, err := auth.RecoveryCodes(ctx)
		return codes, err
	})
	secure.HTTP("DELETE /two-factor").Command(func(ctx context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
		err := auth.DisableTwoFactor(ctx)
		return core.NoOutput{}, err
	})
}

const hashKey = "MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY="

func memberOptions[S any](app S, users any, routes func(*S)) origo.Options[S] {
	return origo.Options[S]{
		App:    app,
		Config: origo.Config{Name: "Blog & Co", Channels: []core.Channel{web.New(web.Config{})}},
		Env:    origo.NewEnv(map[string]string{"HASH_DRIVER": "bcrypt", "HASH_BCRYPT_COST": "4", "HASH_KEY": hashKey}),
		Configure: func(cfg *origo.Config, _ *origo.Env) {
			origo.Section[auth.Config](cfg).Users = users
		},
		Register: routes,
	}
}

func TestTwoFactor(t *testing.T) {
	clock := origotest.FreezeTime(time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC))
	users := &members{ana: member{Email: "ana@example.com"}}
	var seed *core.Command[loginInput, core.NoOutput]
	c := origotest.New(t, memberOptions(memberApp{}, users, func(a *memberApp) {
		twoFactorRoutes(a)
		seed = a.Command(func(ctx context.Context, in loginInput) (core.NoOutput, core.NoErrors) {
			var err error
			users.ana.Password, err = hash.Make(ctx, in.Password)
			return core.NoOutput{}, err
		})
	}), origotest.WithClock(clock))
	login := loginInput{Name: "ana@example.com", Password: "correct horse"}
	if _, err := seed.Call(t.Context(), login); err != nil {
		t.Fatal(err)
	}

	b := sessiontest.NewBrowser(c)
	b.HTTP("POST /login", origotest.JSON(login)).OK()
	b.HTTP("POST /two-factor").Status(423)
	b.HTTP("POST /confirm-password", origotest.JSON(confirmInput{"correct horse"})).OK()
	b.HTTP("POST /two-factor/confirm", origotest.JSON(codeInput{"123456"})).
		Status(422).Field("code", "The provided two-factor authentication code was invalid.")
	var setup, again setupOutput
	b.HTTP("POST /two-factor").OK().Decode(&setup)
	b.HTTP("POST /two-factor").OK().Decode(&again)
	if again != setup {
		t.Error("enabling twice changed the pending setup")
	}
	if want := "otpauth://totp/Blog%20%26%20Co:ana%40example.com?secret=" + setup.Secret + "&issuer=Blog%20%26%20Co"; setup.URL != want {
		t.Errorf("URL = %q, want %q", setup.URL, want)
	}
	if u, err := url.Parse(setup.URL); err != nil || u.Query().Get("issuer") != "Blog & Co" || u.Path != "/Blog & Co:ana@example.com" {
		t.Errorf("url.Parse = %v, %v", u, err)
	}
	if !regexp.MustCompile(`^<svg [^>]*width="2\d\d" [^>]*>.*<path fill="#000000" d="M4 4h7v1h-7z.*"/></svg>$`).MatchString(setup.QRCode) {
		t.Errorf("SVG = %.300s", setup.QRCode)
	}
	b.HTTP("GET /two-factor/recovery-codes").OK().JSONEq("[]")
	b.HTTP("POST /two-factor/confirm", origotest.JSON(codeInput{"000000"})).Status(422)
	var codes, left []string
	first := authtest.TwoFactorCode(t, setup.Secret, clock.Now())
	b.HTTP("POST /two-factor/confirm", origotest.JSON(codeInput{" " + first + " "})).OK().Decode(&codes)
	if len(codes) != 8 || !regexp.MustCompile(`^([a-km-np-z2-9]{5}-[a-km-np-z2-9]{5},?){8}$`).MatchString(strings.Join(codes, ",")) {
		t.Errorf("recovery codes = %q", codes)
	}
	b.HTTP("POST /two-factor").OK().JSON("secret", "") // has it already

	b = sessiontest.NewBrowser(c)
	b.HTTP("POST /two-factor/challenge", origotest.JSON(codeInput{first})).
		Status(401).Code("unauthenticated").Category(core.CategoryUnauthenticated)
	b.HTTP("POST /login", origotest.JSON(login)).OK().JSONEq(`{"two_factor":true}`)
	b.HTTP("GET /me").Status(401)
	b.HTTP("POST /two-factor/challenge", origotest.JSON(codeInput{first})).
		Status(422).Field("code", "The provided two-factor authentication code was invalid.") // used by the setup
	clock.Travel(30 * time.Second)
	b.HTTP("POST /two-factor/challenge", origotest.JSON(codeInput{authtest.TwoFactorCode(t, setup.Secret, clock.Now())})).OK()
	b.HTTP("GET /me").OK().JSON("email", "ana@example.com")
	b.HTTP("POST /two-factor/challenge", origotest.JSON(codeInput{codes[0]})).Status(401) // nothing waits any more

	b = sessiontest.NewBrowser(c)
	b.HTTP("POST /login", origotest.JSON(login)).OK().JSONEq(`{"two_factor":true}`)
	b.HTTP("POST /typed-login", origotest.JSON(login)).OK().JSON("next", "code")
	b.HTTP("POST /two-factor/challenge", origotest.JSON(codeInput{strings.ToUpper(codes[3])})).OK()
	b.HTTP("GET /two-factor/recovery-codes").Status(423)
	b.HTTP("POST /confirm-password", origotest.JSON(confirmInput{"correct horse"})).OK()
	b.HTTP("GET /two-factor/recovery-codes").OK().Decode(&left)
	if !slices.Equal(left, slices.Delete(codes, 3, 4)) {
		t.Errorf("codes left = %q", left)
	}
	b.HTTP("DELETE /two-factor").OK()
	b.HTTP("GET /me").OK()
	b = sessiontest.NewBrowser(c)
	b.HTTP("POST /login", origotest.JSON(login)).OK()
	b.HTTP("GET /me").OK()
}

// The vectors of RFC 6238, appendix B, for SHA-1. Apps show the last six of the eight digits.
func TestTwoFactorCode(t *testing.T) {
	const secret = "GEZDGNBVGY3TQOJQGEZDGNBVGY3TQOJQ" // "12345678901234567890"
	for unix, want := range map[int64]string{
		59: "287082", 1111111109: "081804", 1111111111: "050471", 1234567890: "005924", 2000000000: "279037", 20000000000: "353130",
	} {
		if got := authtest.TwoFactorCode(t, secret, time.Unix(unix, 0)); got != want {
			t.Errorf("at %d: %s, want %s", unix, got, want)
		}
	}
}

func TestTwoFactorShowsNoSecrets(t *testing.T) {
	var log bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&log, nil))
	var c auth.TwoFactorCredentials
	if err := c.Scan("id.ciphertext"); err != nil {
		t.Fatal(err)
	}
	if err := c.Scan(7); err == nil {
		t.Error("Scan accepted a number")
	}
	for _, v := range []any{c, &c, auth.TwoFactorSetup{}, member{TwoFactor: &c}} {
		logger.Info("x", "v", v)
		for _, verb := range []string{"%v", "%+v", "%#v", "%s", "%x"} {
			fmt.Fprintf(&log, verb, v)
		}
	}
	if s := log.String(); strings.Contains(s, "ciphertext") || strings.Contains(s, fmt.Sprintf("%x", "ciphertext")) || !strings.Contains(s, "TwoFactorSetup([redacted])") {
		t.Errorf("log = %s", s)
	}
	if out, err := json.Marshal(c); err == nil {
		t.Errorf("JSON = %s", out)
	}
	if v, err := (auth.TwoFactorCredentials{}).Value(); v != nil || err != nil {
		t.Errorf("Value of nothing = %v, %v", v, err)
	}
}

// After a change of HASH_KEY the codes work with the old key in HASH_PREVIOUS_KEYS, and
// using one encrypts the credentials with the new key.
func TestTwoFactorKeyRotation(t *testing.T) {
	const newKey = "ZmVkY2JhOTg3NjU0MzIxMGZlZGNiYTk4NzY1NDMyMTA="
	users := &members{ana: member{Email: "ana@example.com"}}
	type run func(func(context.Context) error)
	start := func(key, previous string) (*origotest.Client, run) {
		var body func(context.Context) error
		var cmd *core.Command[core.NoInput, core.NoOutput]
		o := memberOptions(memberApp{}, users, func(a *memberApp) {
			twoFactorRoutes(a)
			cmd = a.Command(func(ctx context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
				err := body(ctx)
				return core.NoOutput{}, err
			})
		})
		o.Env = o.Env.With(map[string]string{"HASH_KEY": key})
		if previous != "" {
			o.Env = o.Env.With(map[string]string{"HASH_PREVIOUS_KEYS": previous})
		}
		return origotest.New(t, o), func(f func(context.Context) error) {
			t.Helper()
			body = f
			if _, err := cmd.Call(t.Context(), core.NoInput{}); err != nil {
				t.Fatal(err)
			}
		}
	}
	_, inOld := start(hashKey, "")
	var codes []string
	inOld(func(ctx context.Context) (err error) {
		if users.ana.Password, err = hash.Make(ctx, "correct horse"); err != nil {
			return err
		}
		if users.ana.TwoFactor, err = auth.GenerateTwoFactorCredentials(ctx); err != nil {
			return err
		}
		codes, err = users.ana.TwoFactor.RecoveryCodes(ctx)
		return err
	})
	c, _ := start(newKey, hashKey)
	b := sessiontest.NewBrowser(c)
	b.HTTP("POST /login", origotest.JSON(loginInput{"ana@example.com", "correct horse"})).OK()
	b.HTTP("POST /two-factor/challenge", origotest.JSON(codeInput{codes[0]})).OK()
	_, inNew := start(newKey, "")
	inNew(func(ctx context.Context) error {
		left, err := users.ana.TwoFactor.RecoveryCodes(ctx)
		if !slices.Equal(left, codes[1:]) {
			t.Errorf("codes left = %q, want %q", left, codes[1:])
		}
		return err
	})
}

// Pointers declares its two-factor methods on pointer receivers.
type Pointers struct{ user }

func (*Pointers) TwoFactorCredentials() *auth.TwoFactorCredentials { return nil }
func (*Pointers) TwoFactorAccount() string                         { return "" }

type pointersApp struct {
	core.Core[pointersApp]
	auth.Auth[pointersApp, Pointers]
}

// onlyUsers hides the UpdateTwoFactor of members.
type onlyUsers struct{ auth.Users[member] }

func TestTwoFactorFailsAtStart(t *testing.T) {
	onlyCause := func(err error) {
		t.Helper()
		if err != nil && strings.Contains(err.Error(), "no resolver gives") {
			t.Errorf("the commands that take the user are reported too: %v", err)
		}
	}
	start := func(users any, change func(*origo.Options[memberApp])) error {
		t.Helper()
		o := memberOptions(memberApp{}, users, twoFactorRoutes)
		change(&o)
		_, err := origo.New(o)
		onlyCause(err)
		return err
	}
	noKey := start(&members{}, func(o *origo.Options[memberApp]) { o.Env = origo.NewEnv(nil) })
	if !errors.Is(noKey, hash.ErrNoKey) {
		t.Errorf("without HASH_KEY: %v", noKey)
	}
	if err := start(onlyUsers{&members{}}, func(*origo.Options[memberApp]) {}); err == nil || !strings.Contains(err.Error(), "auth.TwoFactorUpdater") {
		t.Errorf("Users without UpdateTwoFactor: %v", err)
	}
	_, err := origo.New(memberOptions(pointersApp{}, nil, func(a *pointersApp) {
		a.WithAuth().HTTP("GET /me").Command(func(context.Context, core.NoInput) (core.NoOutput, core.NoErrors) {
			return core.NoOutput{}, nil
		})
	}))
	if err == nil || !strings.Contains(err.Error(), "value receivers") {
		t.Errorf("pointer receivers: %v", err)
	}
	onlyCause(err)
}

// A model without the methods can't use two-factor authentication, and says what to add.
func TestTwoFactorNeedsTheMethods(t *testing.T) {
	var got error
	ana := &user{Name: "ana"}
	c := origotest.New(t, options(app{}, ana, func(a *app) {
		a.Public().HTTP("POST /enable").Command(func(ctx context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
			if err := auth.LoginWithTwoFactor(ctx, ana, false); err != nil {
				return core.NoOutput{}, err
			}
			got = auth.EnableTwoFactor(ctx)
			return core.NoOutput{}, nil
		})
	}))
	c.HTTP("POST /enable").OK()
	if got == nil || !strings.Contains(got.Error(), "auth.TwoFactorAuthenticatable") {
		t.Errorf("err = %v", got)
	}
}
