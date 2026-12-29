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
func (u verifiableUser) HasVerifiedEmail() bool       { return u.VerifiedAt != nil }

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

func (m *memoryVerifiableUsers) MarkEmailAsVerified(_ context.Context, u *verifiableUser, at time.Time) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	stored, ok := m.users[u.Name]
	if !ok || stored.VerifiedAt != nil || stored.Email != u.Email {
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
	var sentCount, verifiedCount int
	var deliverErr error
	var verifiedCmd *core.Command[core.NoInput, string]

	clock := origotest.FreezeTime(time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC))
	o := origo.Options[verifiableApp]{
		Config: origo.Config{Channels: []core.Channel{web.New(web.Config{}), cli.New(cli.Config{})}},
		Env: origo.NewEnv(map[string]string{
			"HASH_DRIVER":      "bcrypt",
			"HASH_BCRYPT_COST": "4",
			"HASH_KEY":         testKey(),
		}),
		Configure: func(cfg *origo.Config, _ *origo.Env) {
			origo.Section[auth.Config](cfg).Users = store
		},
		Register: func(a *verifiableApp) {
			a.ON(auth.Event[auth.EmailVerificationSent[verifiableUser]]()).Command(func(_ context.Context, _ auth.EmailVerificationSent[verifiableUser]) (core.NoOutput, core.NoErrors) {
				sentCount++
				return core.NoOutput{}, nil
			})
			a.ON(auth.Event[auth.EmailVerified[verifiableUser]]()).Command(func(_ context.Context, _ auth.EmailVerified[verifiableUser]) (core.NoOutput, core.NoErrors) {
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
				err = auth.SendVerificationLinkWith(ctx, u, func(_ context.Context, u *verifiableUser, raw string) error {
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
				if err := auth.SendVerificationLinkWith[verifiableUser](ctx, nil, func(context.Context, *verifiableUser, string) error { return nil }); err == nil || !strings.Contains(err.Error(), "not nil") {
					t.Errorf("nil user = %v", err)
				}
				u := &verifiableUser{Name: "ana", Email: "ana@example.com"}
				if err := auth.SendVerificationLinkWith(ctx, u, nil); err == nil || !strings.Contains(err.Error(), "not nil") {
					t.Errorf("nil deliver = %v", err)
				}
				blank := &verifiableUser{Name: "ana", Email: "   "}
				if err := auth.SendVerificationLinkWith(ctx, blank, func(context.Context, *verifiableUser, string) error { return nil }); err == nil || !strings.Contains(err.Error(), "email") {
					t.Errorf("blank email = %v", err)
				}
				noID := &verifiableUser{Name: "", Email: "ana@example.com"}
				if err := auth.SendVerificationLinkWith(ctx, noID, func(context.Context, *verifiableUser, string) error { return nil }); err == nil || !strings.Contains(err.Error(), "identifier") {
					t.Errorf("empty id = %v", err)
				}
				return core.NoOutput{}, nil
			})
			verifiedCmd = a.RequireVerifiedEmail().HTTP("GET /verified").Command(func(_ context.Context, _ core.NoInput) (string, core.NoErrors) {
				return "ok", nil
			})
		},
	}
	c := origotest.New(t, o, origotest.WithClock(clock))
	c.CLI("guards").OK()

	// Nothing is sent when delivery fails.
	deliverErr = errors.New("smtp down")
	c.CLI("send", "--name", "ana").Category(core.CategoryInternal)
	deliverErr = nil

	c.CLI("send", "--name", "ana").OK()
	if token == "" || sentCount != 1 {
		t.Fatalf("token=%q sentCount=%d", token, sentCount)
	}
	// RequireVerifiedEmail rejects guests with Unauthenticated and unverified users with EmailUnverified.
	if _, err := verifiedCmd.Call(t.Context(), core.NoInput{}); !errors.Is(err, auth.Unauthenticated{}) {
		t.Errorf("guest = %v, want Unauthenticated", err)
	}
	u, _ := store.Find(t.Context(), "ana")
	if _, err := verifiedCmd.Call(auth.WithUser(t.Context(), u), core.NoInput{}); !errors.Is(err, auth.EmailUnverified{}) {
		t.Errorf("unverified = %v, want EmailUnverified", err)
	}

	// Invalid tokens are rejected.
	first := "A"
	if token[:1] == first {
		first = "B"
	}
	for _, bad := range []string{"", "not-base64!!!", "wrong", first + token[1:]} {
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
	// SendVerificationLinkWith on already-verified user is a no-op.
	c.CLI("send", "--name", "ana").OK()
	if sentCount != 1 {
		t.Errorf("already-verified send sent again: %d", sentCount)
	}
	// RequireVerifiedEmail now succeeds.
	u, _ = store.Find(t.Context(), "ana")
	if out, err := verifiedCmd.Call(auth.WithUser(t.Context(), u), core.NoInput{}); err != nil || out != "ok" {
		t.Errorf("verified call = %q, %v", out, err)
	}
}

func TestRequireVerifiedEmailNeedsMustVerifyEmail(t *testing.T) {
	// app embeds auth.Auth[app, user], where user does not implement auth.MustVerifyEmail.
	for name, routes := range map[string]func(*app){
		"direct": func(a *app) {
			a.RequireVerifiedEmail().HTTP("GET /secret").Command(func(_ context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
				return core.NoOutput{}, nil
			})
		},
		"branch": func(a *app) {
			b := a.RequireVerifiedEmail().Branch()
			b.HTTP("GET /secret").Command(func(_ context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
				return core.NoOutput{}, nil
			})
		},
		"public": func(a *app) {
			a.RequireVerifiedEmail().Public().HTTP("GET /secret").Command(func(_ context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
				return core.NoOutput{}, nil
			})
		},
	} {
		t.Run(name, func(t *testing.T) {
			o := options(app{}, &user{Name: "ana"}, routes)
			_, err := origo.New(o)
			if err == nil || !strings.Contains(err.Error(), "RequireVerifiedEmail") || !strings.Contains(err.Error(), "auth.MustVerifyEmail") {
				t.Fatalf("origo.New with non-MustVerifyEmail user = %v, want RequireVerifiedEmail build error", err)
			}
		})
	}
}

func TestSendVerificationLinkWithRejectsWrongUserModel(t *testing.T) {
	// app embeds auth.Auth[app, user]; calling SendVerificationLinkWith[verifiableUser] fails closed.
	var wrongModelErr error
	o := options(app{}, &user{Name: "ana"}, func(a *app) {
		a.CLI("check").Command(func(ctx context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
			u := &verifiableUser{Name: "ana", Email: "ana@example.com"}
			wrongModelErr = auth.SendVerificationLinkWith(ctx, u, func(context.Context, *verifiableUser, string) error { return nil })
			return core.NoOutput{}, nil
		})
	})
	o.Channels = append(o.Channels, cli.New(cli.Config{}))
	origotest.New(t, o).CLI("check").OK()
	if wrongModelErr == nil || !strings.Contains(wrongModelErr.Error(), "embed auth.Auth") {
		t.Errorf("wrong user model = %v, want embed auth.Auth error", wrongModelErr)
	}
}

func TestEmailVerificationConfigAndMissingDependencies(t *testing.T) {
	for name, tc := range map[string]struct {
		want string
		cfg  auth.EmailVerificationConfig
	}{
		"defaults":     {"", auth.EmailVerificationConfig{}},
		"custom":       {"", auth.EmailVerificationConfig{TTL: 2 * time.Hour}},
		"negative ttl": {"EmailVerification.TTL", auth.EmailVerificationConfig{TTL: -1}},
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
	if err := auth.SendVerificationLinkWith(t.Context(), u, func(context.Context, *verifiableUser, string) error { return nil }); err == nil {
		t.Error("SendVerificationLinkWith accepted ctx without app")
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
		Config: origo.Config{Channels: []core.Channel{cli.New(cli.Config{})}},
		Env:    origo.NewEnv(map[string]string{"HASH_DRIVER": "bcrypt", "HASH_BCRYPT_COST": "4"}),
		Configure: func(cfg *origo.Config, _ *origo.Env) {
			origo.Section[auth.Config](cfg).Users = store
		},
		Register: func(a *verifiableApp) {
			a.CLI("check").Command(func(ctx context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
				sendErr = auth.SendVerificationLinkWith(ctx, u, func(context.Context, *verifiableUser, string) error { return nil })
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
		Config: origo.Config{Channels: []core.Channel{cli.New(cli.Config{})}},
		Env:    origo.NewEnv(map[string]string{"HASH_DRIVER": "bcrypt", "HASH_BCRYPT_COST": "4", "HASH_KEY": testKey()}),
		Configure: func(cfg *origo.Config, _ *origo.Env) {
			origo.Section[auth.Config](cfg).Users = &nonVerifierUsers{users: map[string]verifiableUser{
				"ana": {Name: "ana", Email: "ana@example.com"},
			}}
		},
		Register: func(a *verifiableApp) {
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
