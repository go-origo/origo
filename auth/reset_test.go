package auth_test

import (
	"context"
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
)

// memoryUsers is an auth.Users without a database. Logins are the names.
type memoryUsers struct {
	mu    sync.Mutex
	users map[string]user
}

func (m *memoryUsers) Find(_ context.Context, id string) (*user, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if u, ok := m.users[id]; ok {
		return &u, nil
	}
	return nil, auth.ErrUserNotFound
}

func (m *memoryUsers) FindForLogin(ctx context.Context, login string) (*user, error) {
	return m.Find(ctx, login)
}

func (m *memoryUsers) FindByEmail(ctx context.Context, email string) (*user, error) {
	return m.Find(ctx, email)
}

func (m *memoryUsers) UpdatePassword(_ context.Context, u *user, hashed string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.users[u.Name].Password != u.Password {
		return false, nil
	}
	m.users[u.Name] = user{u.Name, hashed}
	return true, nil
}

func (*memoryUsers) UpdateRememberToken(context.Context, *user, string) error { return nil }

type resetInput struct {
	Name     string `json:"name"`
	Token    string `json:"token"`
	Password string `json:"password"`
}

// A reset needs neither a database nor a session: here it runs from the CLI.
func TestPasswordResetWithoutADatabase(t *testing.T) {
	store := &memoryUsers{users: map[string]user{"ana": {Name: "ana", Password: "none"}}}
	var token string
	var throttledIP string
	var sawThrottle bool
	o := options(app{}, nil, func(a *app) {
		a.On(auth.Event[auth.PasswordResetThrottled]()).Command(func(_ context.Context, ev auth.PasswordResetThrottled) (core.NoOutput, core.NoErrors) {
			sawThrottle, throttledIP = true, ev.IP
			return core.NoOutput{}, nil
		})
		a.CLI("forgot").Command(func(ctx context.Context, in struct {
			Name string `json:"name"`
		}) (core.NoOutput, core.NoErrors) {
			err := auth.SendResetLinkWith(ctx, in.Name, func(_ context.Context, u *user, raw string) error {
				if u.Name != in.Name {
					t.Errorf("a token for %s", u.Name)
				}
				token = raw
				return nil
			})
			return core.NoOutput{}, err
		})
		a.CLI("reset").Command(func(ctx context.Context, in resetInput) (user, core.NoErrors) {
			u, err := auth.ResetPassword[user](ctx, in.Name, in.Token, in.Password)
			if err != nil {
				return user{}, err
			}
			if ok, err := hash.Check(ctx, in.Password, u.Password); err != nil || !ok {
				t.Errorf("the returned user does not have the new password: %v", err)
			}
			return *u, nil
		})
		a.CLI("nil").Command(func(ctx context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
			if err := auth.SendResetLinkWith[user](ctx, "ana", nil); err == nil || !strings.Contains(err.Error(), "not nil") {
				t.Errorf("without deliver = %v", err)
			}
			return core.NoOutput{}, nil
		})
	})
	o.Channels = append(o.Channels, cli.New(cli.Config{}))
	configure := o.Configure
	o.Configure = func(cfg *origo.Config, env *origo.Env) {
		configure(cfg, env)
		c := origo.Section[auth.Config](cfg)
		c.Users, c.PasswordReset.Tokens = store, auth.MemoryResetTokens()
	}
	c := origotest.New(t, o)
	c.CLI("nil").OK()
	c.CLI("forgot", "--name", "nobody").OK()
	if token != "" {
		t.Error("a token for nobody")
	}
	c.CLI("forgot", "--name", "ana").OK()
	if len(token) != 43 {
		t.Fatalf("token = %q", token)
	}
	first := token
	c.CLI("forgot", "--name", "ana").OK()
	if token != first {
		t.Error("a second token inside the wait")
	}
	if !sawThrottle || throttledIP != "" {
		t.Errorf("CLI throttle event = %v, %q, want true, \"\"", sawThrottle, throttledIP)
	}
	reset := func(name, token string) *origotest.Result {
		return c.CLI("reset", "--name="+name, "--token="+token, "--password=battery staple")
	}
	for _, in := range [][2]string{{"ana", "wrong"}, {"ana", ""}, {" ", token}, {"nobody", token}} {
		reset(in[0], in[1]).Category(core.CategoryInvalid)
	}
	reset("ana", token).OK()
	reset("ana", token).Category(core.CategoryInvalid)
}

func TestMemoryResetTokens(t *testing.T) {
	ctx, now := t.Context(), time.Now()
	s := auth.MemoryResetTokens()
	put := func(user, hash string, ttl time.Duration) {
		t.Helper()
		if err := s.Put(ctx, auth.ResetTokenRecord{UserID: user, Email: user + "@example.com", TokenHash: hash, CreatedAt: now, ExpiresAt: now.Add(ttl)}); err != nil {
			t.Fatal(err)
		}
	}
	consume := func(user, hash string, want bool) {
		t.Helper()
		if ok, err := s.Consume(ctx, user, hash, now); ok != want || err != nil {
			t.Errorf("Consume(%s, %s) = %v, %v", user, hash, ok, err)
		}
	}
	put("ana", "old", time.Hour)
	put("ana", "h", time.Hour)
	put("bob", "h", 0)
	consume("nobody", "h", false)
	consume("ana", "old", false)
	consume("bob", "h", false) // it expires now
	if n, err := s.Prune(ctx, now); n != 1 || err != nil {
		t.Errorf("Prune = %d, %v", n, err)
	}
	consume("ana", "h", true)
	consume("ana", "h", false)
	put("ana", "h", time.Hour)
	if err := s.Delete(ctx, "ana"); err != nil {
		t.Fatal(err)
	}
	if rec, err := s.Find(ctx, "ana"); rec != nil || err != nil {
		t.Errorf("Find after Delete = %v, %v", rec, err)
	}
}

func TestPasswordResetConfig(t *testing.T) {
	for name, tc := range map[string]struct {
		want string
		cfg  auth.PasswordResetConfig
	}{
		"qualified table":     {"", auth.PasswordResetConfig{Table: "auth.reset_tokens"}},
		"default db tokens":   {"", auth.PasswordResetConfig{Tokens: auth.DatabaseResetTokens("")}},
		"negative ttl":        {"PasswordReset.TTL", auth.PasswordResetConfig{TTL: -1}},
		"negative throttle":   {"PasswordReset.Throttle", auth.PasswordResetConfig{Throttle: -1}},
		"bad table":           {"PasswordReset.Table", auth.PasswordResetConfig{Table: `secret"; DROP`}},
		"bad db tokens table": {"PasswordReset.Table", auth.PasswordResetConfig{Tokens: auth.DatabaseResetTokens(`secret"; DROP`)}},
	} {
		o := options(app{}, nil, func(*app) {})
		configure := o.Configure
		o.Configure = func(cfg *origo.Config, env *origo.Env) {
			configure(cfg, env)
			origo.Section[auth.Config](cfg).PasswordReset = tc.cfg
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
		if err == nil || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), "secret") {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := auth.PrunePasswordResetTokens(t.Context()); err == nil {
		t.Error("a ctx of no app was accepted")
	}
	if _, err := auth.ResetPassword[user](t.Context(), "ana", "x", "y"); err == nil {
		t.Error("a ctx of no app was accepted")
	}
}
