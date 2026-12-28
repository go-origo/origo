package auth_test

import (
	"context"
	"encoding/base64"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/auth"
	"github.com/go-origo/origo/cli"
	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/hash"
	origotest "github.com/go-origo/origo/testing"
	"github.com/go-origo/origo/web"
)

type verifiableUser struct {
	Name       string     `json:"name"`
	Email      string     `json:"email"`
	Password   string     `json:"-"`
	VerifiedAt *time.Time `json:"verified_at,omitempty"`
}

func (u verifiableUser) AuthIdentifier() string       { return u.Name }
func (u verifiableUser) AuthPassword() string         { return u.Password }
func (verifiableUser) AuthRememberToken() string      { return "" }
func (u verifiableUser) EmailForVerification() string { return u.Email }
func (u verifiableUser) EmailVerified() bool          { return u.VerifiedAt != nil }

type memoryVerifiableUsers struct {
	mu    sync.Mutex
	users map[string]verifiableUser
}

func (m *memoryVerifiableUsers) Find(_ context.Context, id string) (*verifiableUser, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if u, ok := m.users[id]; ok {
		return &u, nil
	}
	return nil, nil
}

func (m *memoryVerifiableUsers) FindByEmail(ctx context.Context, email string) (*verifiableUser, error) {
	return m.Find(ctx, email)
}

func (m *memoryVerifiableUsers) FindForLogin(ctx context.Context, login string) (*verifiableUser, error) {
	return m.Find(ctx, login)
}

func (m *memoryVerifiableUsers) UpdatePassword(_ context.Context, u *verifiableUser, hashed string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	stored := m.users[u.Name]
	if stored.Password != u.Password {
		return false, nil
	}
	stored.Password = hashed
	m.users[u.Name] = stored
	return true, nil
}

func (*memoryVerifiableUsers) UpdateRememberToken(context.Context, *verifiableUser, string) error {
	return nil
}

func (m *memoryVerifiableUsers) MarkEmailVerified(_ context.Context, u *verifiableUser, at time.Time) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	stored, ok := m.users[u.Name]
	if !ok || stored.VerifiedAt != nil || !strings.EqualFold(stored.Email, u.Email) {
		return false, nil
	}
	t := at.UTC()
	stored.VerifiedAt = &t
	m.users[u.Name] = stored
	return true, nil
}

// nonVerifierUsers implements auth.Users[verifiableUser] without auth.EmailVerifier.
type nonVerifierUsers struct {
	mu    sync.Mutex
	users map[string]verifiableUser
}

func (m *nonVerifierUsers) Find(_ context.Context, id string) (*verifiableUser, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if u, ok := m.users[id]; ok {
		return &u, nil
	}
	return nil, nil
}
func (m *nonVerifierUsers) FindByEmail(ctx context.Context, email string) (*verifiableUser, error) {
	return m.Find(ctx, email)
}

func (m *nonVerifierUsers) FindForLogin(ctx context.Context, login string) (*verifiableUser, error) {
	return m.Find(ctx, login)
}
func (*nonVerifierUsers) UpdatePassword(context.Context, *verifiableUser, string) (bool, error) {
	return true, nil
}
func (*nonVerifierUsers) UpdateRememberToken(context.Context, *verifiableUser, string) error {
	return nil
}

type verifiableApp struct {
	core.Core[verifiableApp]
	auth.Auth[verifiableApp, verifiableUser]
}

func testKey() string {
	return base64.StdEncoding.EncodeToString([]byte("0123456789abcdef0123456789abcdef"))
}

// Email verification needs no database or session: here it runs from the CLI and Call.
func TestEmailVerificationWithoutADatabase(t *testing.T) {
	store := &memoryVerifiableUsers{users: map[string]verifiableUser{
		"ana": {Name: "ana", Email: "ana@example.com", Password: "none"},
	}}
	var token string
	var sentCount, verifiedCount, throttledCount int
	var throttledEv auth.EmailVerificationThrottled
	var deliverErr error
	var verifiedCmd *core.Command[core.NoInput, string]

	clock := origotest.FreezeTime(time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC))
	o := origo.Options[verifiableApp]{
		Config: origo.Config{HTTP: &web.Config{}, CLI: &cli.Config{}},
		Env: origo.NewEnv(map[string]string{
			"HASH_DRIVER":      "bcrypt",
			"HASH_BCRYPT_COST": "4",
			"HASH_KEY":         testKey(),
		}),
		Configure: func(cfg *origo.Config, _ *origo.Env) {
			origo.Section[auth.Config](cfg).Users = store
		},
		Routes: func(a *verifiableApp) {
			a.On(auth.Event[auth.EmailVerificationSent[verifiableUser]]()).Command(func(_ context.Context, _ auth.EmailVerificationSent[verifiableUser]) (core.NoOutput, core.NoErrors) {
				sentCount++
				return core.NoOutput{}, nil
			})
			a.On(auth.Event[auth.EmailVerificationThrottled]()).Command(func(_ context.Context, ev auth.EmailVerificationThrottled) (core.NoOutput, core.NoErrors) {
				throttledCount++
				throttledEv = ev
				return core.NoOutput{}, nil
			})
			a.On(auth.Event[auth.EmailVerified[verifiableUser]]()).Command(func(_ context.Context, _ auth.EmailVerified[verifiableUser]) (core.NoOutput, core.NoErrors) {
				verifiedCount++
				return core.NoOutput{}, nil
			})
			a.CLI("send").Command(func(ctx context.Context, in struct {
				Name string `json:"name"`
			}) (core.NoOutput, core.NoErrors) {
				u, err := store.Find(ctx, in.Name)
				if err != nil {
					return core.NoOutput{}, err
				}
				err = auth.SendEmailVerification(ctx, u, func(_ context.Context, u *verifiableUser, raw string) error {
					if u.Name != in.Name {
						t.Errorf("a token for %s", u.Name)
					}
					if deliverErr != nil {
						return deliverErr
					}
					token = raw
					return nil
				})
				return core.NoOutput{}, err
			})
			a.CLI("verify").Command(func(ctx context.Context, in struct {
				Token string `json:"token"`
			}) (verifiableUser, core.NoErrors) {
				u, err := auth.VerifyEmail[verifiableUser](ctx, in.Token)
				if err != nil {
					return verifiableUser{}, err
				}
				return *u, nil
			})
			a.CLI("guards").Command(func(ctx context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
				if err := auth.SendEmailVerification[verifiableUser](ctx, nil, func(context.Context, *verifiableUser, string) error { return nil }); err == nil || !strings.Contains(err.Error(), "not nil") {
					t.Errorf("nil user = %v", err)
				}
				u := &verifiableUser{Name: "ana", Email: "ana@example.com"}
				if err := auth.SendEmailVerification(ctx, u, nil); err == nil || !strings.Contains(err.Error(), "not nil") {
					t.Errorf("nil deliver = %v", err)
				}
				blank := &verifiableUser{Name: "ana", Email: "   "}
				if err := auth.SendEmailVerification(ctx, blank, func(context.Context, *verifiableUser, string) error { return nil }); err == nil || !strings.Contains(err.Error(), "email") {
					t.Errorf("blank email = %v", err)
				}
				noID := &verifiableUser{Name: "", Email: "ana@example.com"}
				if err := auth.SendEmailVerification(ctx, noID, func(context.Context, *verifiableUser, string) error { return nil }); err == nil || !strings.Contains(err.Error(), "identifier") {
					t.Errorf("empty id = %v", err)
				}
				return core.NoOutput{}, nil
			})
			verifiedCmd = a.WithVerified().HTTP("GET /verified").Command(func(_ context.Context, _ core.NoInput) (string, core.NoErrors) {
				return "ok", nil
			})
		},
	}
	c := origotest.New(t, o, origotest.WithClock(clock))
	c.CLI("guards").OK()

	// Delivery failure clears throttle so the user can ask again at once.
	deliverErr = errors.New("smtp down")
	c.CLI("send", "--name", "ana").Category(core.CategoryInternal)
	deliverErr = nil

	c.CLI("send", "--name", "ana").OK()
	if token == "" || sentCount != 1 {
		t.Fatalf("token=%q sentCount=%d", token, sentCount)
	}
	// Second immediate request is throttled.
	c.CLI("send", "--name", "ana").Category(core.CategoryLimited)
	if throttledCount != 1 || throttledEv.UserID != "ana" || throttledEv.Email != "ana@example.com" || throttledEv.IP != "" || throttledEv.RetryAfter <= 0 {
		t.Errorf("throttled = %d, %+v", throttledCount, throttledEv)
	}

	// WithVerified rejects guests with Unauthenticated and unverified users with EmailUnverified.
	if _, err := verifiedCmd.Call(t.Context(), core.NoInput{}); !errors.Is(err, auth.Unauthenticated{}) {
		t.Errorf("guest = %v, want Unauthenticated", err)
	}
	u, _ := store.Find(t.Context(), "ana")
	if _, err := verifiedCmd.Call(auth.WithUser(t.Context(), u), core.NoInput{}); !errors.Is(err, auth.EmailUnverified{}) {
		t.Errorf("unverified = %v, want EmailUnverified", err)
	}

	// Invalid tokens are rejected.
	for _, bad := range []string{"", "not-base64!!!", "wrong", token[:len(token)-2] + "AA"} {
		c.CLI("verify", "--token="+bad).Category(core.CategoryInvalid)
	}

	// Valid token verifies the user.
	c.CLI("verify", "--token="+token).OK()
	if verifiedCount != 1 {
		t.Fatalf("verifiedCount = %d, want 1", verifiedCount)
	}
	// Idempotent second verification does not re-dispatch.
	c.CLI("verify", "--token="+token).OK()
	if verifiedCount != 1 {
		t.Fatalf("verifiedCount after repeat = %d, want 1", verifiedCount)
	}
	// SendEmailVerification on already-verified user is a no-op (even while throttled).
	c.CLI("send", "--name", "ana").OK()
	if sentCount != 1 || throttledCount != 1 {
		t.Errorf("already-verified send changed counts: sent=%d throttled=%d", sentCount, throttledCount)
	}
	// WithVerified now succeeds.
	u, _ = store.Find(t.Context(), "ana")
	if out, err := verifiedCmd.Call(auth.WithUser(t.Context(), u), core.NoInput{}); err != nil || out != "ok" {
		t.Errorf("verified call = %q, %v", out, err)
	}
}

func TestWithVerifiedBuildRequiresVerifiable(t *testing.T) {
	// app embeds auth.Auth[app, user], where user does not implement auth.Verifiable.
	for name, routes := range map[string]func(*app){
		"direct": func(a *app) {
			a.WithVerified().HTTP("GET /secret").Command(func(_ context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
				return core.NoOutput{}, nil
			})
		},
		"branch": func(a *app) {
			b := a.WithVerified().Branch()
			b.HTTP("GET /secret").Command(func(_ context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
				return core.NoOutput{}, nil
			})
		},
		"public": func(a *app) {
			a.WithVerified().Public().HTTP("GET /secret").Command(func(_ context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
				return core.NoOutput{}, nil
			})
		},
	} {
		t.Run(name, func(t *testing.T) {
			o := options(app{}, &user{Name: "ana"}, routes)
			_, err := origo.New(o)
			if err == nil || !strings.Contains(err.Error(), "WithVerified") || !strings.Contains(err.Error(), "auth.Verifiable") {
				t.Fatalf("origo.New with non-Verifiable user = %v, want WithVerified build error", err)
			}
		})
	}
}

func TestSendEmailVerificationRejectsWrongUserModel(t *testing.T) {
	// app embeds auth.Auth[app, user]; calling SendEmailVerification[verifiableUser] fails closed.
	var wrongModelErr error
	o := options(app{}, &user{Name: "ana"}, func(a *app) {
		a.CLI("check").Command(func(ctx context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
			u := &verifiableUser{Name: "ana", Email: "ana@example.com"}
			wrongModelErr = auth.SendEmailVerification(ctx, u, func(context.Context, *verifiableUser, string) error { return nil })
			return core.NoOutput{}, nil
		})
	})
	o.Config.CLI = &cli.Config{}
	origotest.New(t, o).CLI("check").OK()
	if wrongModelErr == nil || !strings.Contains(wrongModelErr.Error(), "embed auth.Auth") {
		t.Errorf("wrong user model = %v, want embed auth.Auth error", wrongModelErr)
	}
}

func TestEmailVerificationDisableThrottle(t *testing.T) {
	store := &memoryVerifiableUsers{users: map[string]verifiableUser{
		"ana": {Name: "ana", Email: "ana@example.com", Password: "none"},
	}}
	var sent int
	o := origo.Options[verifiableApp]{
		Config: origo.Config{CLI: &cli.Config{}},
		Env: origo.NewEnv(map[string]string{
			"HASH_DRIVER":      "bcrypt",
			"HASH_BCRYPT_COST": "4",
			"HASH_KEY":         testKey(),
		}),
		Configure: func(cfg *origo.Config, _ *origo.Env) {
			c := origo.Section[auth.Config](cfg)
			c.Users = store
			c.EmailVerification.DisableThrottle = true
		},
		Routes: func(a *verifiableApp) {
			a.CLI("send").Command(func(ctx context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
				u, _ := store.Find(ctx, "ana")
				err := auth.SendEmailVerification(ctx, u, func(context.Context, *verifiableUser, string) error {
					sent++
					return nil
				})
				return core.NoOutput{}, err
			})
		},
	}
	c := origotest.New(t, o)
	c.CLI("send").OK()
	c.CLI("send").OK()
	if sent != 2 {
		t.Errorf("sent = %d, want 2 with DisableThrottle", sent)
	}
}

func TestEmailVerificationConfigAndMissingDependencies(t *testing.T) {
	for name, tc := range map[string]struct {
		want string
		cfg  auth.EmailVerificationConfig
	}{
		"defaults":          {"", auth.EmailVerificationConfig{}},
		"custom":            {"", auth.EmailVerificationConfig{TTL: 2 * time.Hour, Throttle: 30 * time.Second}},
		"negative ttl":      {"EmailVerification.TTL", auth.EmailVerificationConfig{TTL: -1}},
		"negative throttle": {"EmailVerification.Throttle", auth.EmailVerificationConfig{Throttle: -1}},
	} {
		o := options(app{}, nil, func(*app) {})
		configure := o.Configure
		o.Configure = func(cfg *origo.Config, env *origo.Env) {
			configure(cfg, env)
			origo.Section[auth.Config](cfg).EmailVerification = tc.cfg
		}
		a, err := origo.New(o)
		if tc.want == "" {
			if err != nil {
				t.Errorf("%s: %v", name, err)
			} else if err := a.Close(t.Context()); err != nil {
				t.Errorf("%s: %v", name, err)
			}
			continue
		}
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v", name, err)
		}
	}

	// No app in context.
	u := &verifiableUser{Name: "ana", Email: "ana@example.com"}
	if err := auth.SendEmailVerification(t.Context(), u, func(context.Context, *verifiableUser, string) error { return nil }); err == nil {
		t.Error("SendEmailVerification accepted ctx without app")
	}
	if _, err := auth.VerifyEmail[verifiableUser](t.Context(), "x"); err == nil {
		t.Error("VerifyEmail accepted ctx without app")
	}

	// Missing HASH_KEY surfaces hash.ErrNoKey cleanly rather than 422.
	store := &memoryVerifiableUsers{users: map[string]verifiableUser{
		"ana": {Name: "ana", Email: "ana@example.com", Password: "none"},
	}}
	var sendErr, verifyErr error
	o := origo.Options[verifiableApp]{
		Config: origo.Config{CLI: &cli.Config{}},
		Env:    origo.NewEnv(map[string]string{"HASH_DRIVER": "bcrypt", "HASH_BCRYPT_COST": "4"}),
		Configure: func(cfg *origo.Config, _ *origo.Env) {
			origo.Section[auth.Config](cfg).Users = store
		},
		Routes: func(a *verifiableApp) {
			a.CLI("check").Command(func(ctx context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
				sendErr = auth.SendEmailVerification(ctx, u, func(context.Context, *verifiableUser, string) error { return nil })
				_, verifyErr = auth.VerifyEmail[verifiableUser](ctx, base64.RawURLEncoding.EncodeToString([]byte("0123456789abcdef")))
				return core.NoOutput{}, nil
			})
		},
	}
	origotest.New(t, o).CLI("check").OK()
	if !errors.Is(sendErr, hash.ErrNoKey) {
		t.Errorf("send without HASH_KEY = %v, want hash.ErrNoKey", sendErr)
	}
	if !errors.Is(verifyErr, hash.ErrNoKey) {
		t.Errorf("verify without HASH_KEY = %v, want hash.ErrNoKey", verifyErr)
	}

	// Users without EmailVerifier fails closed with a descriptive error.
	var noVerifierErr error
	o2 := origo.Options[verifiableApp]{
		Config: origo.Config{CLI: &cli.Config{}},
		Env:    origo.NewEnv(map[string]string{"HASH_DRIVER": "bcrypt", "HASH_BCRYPT_COST": "4", "HASH_KEY": testKey()}),
		Configure: func(cfg *origo.Config, _ *origo.Env) {
			origo.Section[auth.Config](cfg).Users = &nonVerifierUsers{users: map[string]verifiableUser{
				"ana": {Name: "ana", Email: "ana@example.com"},
			}}
		},
		Routes: func(a *verifiableApp) {
			a.CLI("check").Command(func(ctx context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
				_, noVerifierErr = auth.VerifyEmail[verifiableUser](ctx, "anything")
				return core.NoOutput{}, nil
			})
		},
	}
	origotest.New(t, o2).CLI("check").OK()
	if noVerifierErr == nil || !strings.Contains(noVerifierErr.Error(), "EmailVerifier") {
		t.Errorf("without EmailVerifier = %v, want EmailVerifier error", noVerifierErr)
	}
}
