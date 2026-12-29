package passkeys

import (
	"context"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/go-webauthn/webauthn/protocol"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/auth"
	"github.com/go-origo/origo/auth/passkeys/internal/device"
	"github.com/go-origo/origo/cache"
	"github.com/go-origo/origo/core"
)

// The tests against databases are in internal/passkeyse2e, which builds only in the workspace.

func TestConfiguration(t *testing.T) {
	for _, tc := range []struct {
		name     string
		env      map[string]string
		party    string
		origins  string
		want     string // empty for an app that starts
		warnings int
	}{
		{name: "nothing", party: "localhost", origins: "http://localhost:8080", warnings: 1},
		{
			name:  "the frontend",
			env:   map[string]string{"APP_URL": "https://api.example.com", "APP_FRONTEND_URL": "https://app.example.com"},
			party: "app.example.com", origins: "https://app.example.com",
		},
		{
			name: "subdomains",
			env: map[string]string{
				"APP_FRONTEND_URL": "https://app.example.com", "PASSKEYS_RELYING_PARTY_ID": "example.com",
				"PASSKEYS_ALLOWED_ORIGINS": "https://app.example.com, https://admin.example.com", "PASSKEYS_TIMEOUT": "2m",
			},
			party: "example.com", origins: "https://app.example.com https://admin.example.com",
		},
		{
			name: "capital letters", env: map[string]string{"APP_FRONTEND_URL": "https://App.Example.com"},
			party: "app.example.com", origins: "https://App.Example.com",
		},
		{
			name:  "capital letters in the domain",
			env:   map[string]string{"APP_FRONTEND_URL": "https://app.example.com", "PASSKEYS_RELYING_PARTY_ID": "Example.com"},
			party: "example.com", origins: "https://app.example.com",
		},
		{
			name:  "an origin of another domain",
			env:   map[string]string{"APP_FRONTEND_URL": "https://app.example.com", "PASSKEYS_RELYING_PARTY_ID": "example.org"},
			party: "example.org", origins: "https://app.example.com", warnings: 1,
		},
		{
			name: "an origin that only ends like the domain",
			env: map[string]string{
				"PASSKEYS_RELYING_PARTY_ID": "example.com", "PASSKEYS_ALLOWED_ORIGINS": "https://example.com,https://notexample.com",
			},
			party: "example.com", origins: "https://example.com https://notexample.com", warnings: 1,
		},
		{name: "http", env: map[string]string{"APP_FRONTEND_URL": "http://app.example.com"}, party: "app.example.com", origins: "http://app.example.com", warnings: 1},
		{name: "an IP address", env: map[string]string{"APP_FRONTEND_URL": "http://192.0.2.77"}, want: "PASSKEYS_RELYING_PARTY_ID"},
		{name: "a URL as the domain", env: map[string]string{"PASSKEYS_RELYING_PARTY_ID": "https://s3cret.example.com"}, want: "PASSKEYS_RELYING_PARTY_ID"},
		{name: "an origin without a scheme", env: map[string]string{"PASSKEYS_ALLOWED_ORIGINS": "s3cret.example.com"}, want: "PASSKEYS_ALLOWED_ORIGINS"},
		{name: "a page around without a scheme", env: map[string]string{"PASSKEYS_ALLOWED_TOP_ORIGINS": "https://a.example,s3cret.example.com"}, want: "PASSKEYS_ALLOWED_TOP_ORIGINS"},
		{name: "no time", env: map[string]string{"PASSKEYS_TIMEOUT": "0s"}, want: "PASSKEYS_TIMEOUT"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var config *core.Command[core.NoInput, Config]
			opts := origo.Options[core.App]{Env: origo.NewEnv(tc.env), Register: func(a *core.App) {
				config = a.Command(func(ctx context.Context, _ core.NoInput) (Config, core.NoErrors) {
					c, err := module.From(ctx)
					return c, err
				})
			}}
			_, err := origo.New(opts)
			if tc.want != "" {
				if err == nil || !strings.Contains(err.Error(), tc.want) {
					t.Fatalf("New = %v, want %q", err, tc.want)
				}
				if strings.Contains(err.Error(), "s3cret") || strings.Contains(err.Error(), "192.0.2.77") {
					t.Fatalf("New = %v, which quotes a value", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			c, err := config.Call(t.Context(), core.NoInput{})
			if err != nil {
				t.Fatal(err)
			}
			if got := strings.Join(c.AllowedOrigins, " "); c.RelyingPartyID != tc.party || got != tc.origins {
				t.Errorf("relying party %q of %q, want %q of %q", c.RelyingPartyID, got, tc.party, tc.origins)
			}
			var out strings.Builder
			origo.Builtin(opts, []string{"deploy:check"}, &out, &out)
			if got := strings.Count(out.String(), "passkeys: "); got != tc.warnings {
				t.Errorf("deploy:check has %d warnings, want %d:\n%s", got, tc.warnings, &out)
			}
		})
	}
}

func TestLimits(t *testing.T) {
	for _, tc := range []struct {
		limit cache.Limit
		ok    bool
	}{
		{cache.Limit{}, true},
		{cache.Limit{Max: 30, Per: time.Minute}, true},
		{cache.Limit{Max: 30}, false},
		{cache.Limit{Per: time.Minute}, false},
		{cache.Limit{Max: -1, Per: time.Minute}, false},
	} {
		for name, set := range map[string]func(*Config){
			"Throttle":      func(c *Config) { c.Throttle = tc.limit },
			"GuestThrottle": func(c *Config) { c.GuestThrottle = tc.limit },
		} {
			_, err := origo.New(origo.Options[core.App]{Env: origo.NewEnv(nil), Configure: func(cfg *origo.Config, _ *origo.Env) {
				set(origo.Section[Config](cfg))
			}})
			if tc.ok != (err == nil) || err != nil && !strings.Contains(err.Error(), "Config."+name+" must") {
				t.Errorf("New with %s %+v = %v", name, tc.limit, err)
			}
		}
	}
}

type protected struct {
	core.Core[protected]
	auth.Auth[protected, account]
}

func TestStartNeedsKey(t *testing.T) {
	for _, tc := range []struct {
		env map[string]string
		ok  bool
	}{
		{nil, false},
		{map[string]string{"HASH_KEY": "MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY="}, true},
		{map[string]string{"PASSKEYS_USER_HANDLE_SECRET": "secret"}, true},
	} {
		_, err := origo.New(origo.Options[protected]{Env: origo.NewEnv(tc.env)})
		if tc.ok != (err == nil) || err != nil && !strings.Contains(err.Error(), "set HASH_KEY") {
			t.Errorf("New with %v = %v", tc.env, err)
		}
	}
}

type account struct{ id string }

func (a account) AuthIdentifier() string  { return a.id }
func (account) AuthPassword() string      { return "" }
func (account) AuthRememberToken() string { return "" }

type person struct {
	account
	FullName *string `db:"name"`
	Email    string
}

type named struct{ person }

func (named) PasskeyUsername() string    { return "@ana" }
func (named) PasskeyDisplayName() string { return "Ana of Notes" }

func TestNames(t *testing.T) {
	ana := "Ana"
	for _, tc := range []struct {
		user                  auth.Authenticatable
		username, displayName string
	}{
		{account{"7"}, "7", "7"},
		{person{account: account{"7"}, Email: "ana@example.com"}, "ana@example.com", "ana@example.com"},
		{person{account: account{"7"}, Email: "ana@example.com", FullName: &ana}, "ana@example.com", "Ana"},
		{person{account: account{"7"}, FullName: &ana}, "7", "Ana"},
		{named{person{Email: "ana@example.com", FullName: &ana}}, "@ana", "Ana of Notes"},
	} {
		if username, displayName := names(tc.user); username != tc.username || displayName != tc.displayName {
			t.Errorf("names(%+v) = %q, %q, want %q, %q", tc.user, username, displayName, tc.username, tc.displayName)
		}
	}
}

func TestUserHandle(t *testing.T) {
	c := Config{UserHandleSecret: "secret"}
	handle := func(c Config, id string) string {
		h, err := userHandle(t.Context(), c, &account{id})
		if err != nil || len(h) != 64 {
			t.Fatalf("userHandle = %q, %v, want 64 characters", h, err)
		}
		return h
	}
	seven := handle(c, "7")
	if handle(c, "7") != seven {
		t.Error("the same user has two handles")
	}
	if handle(c, "8") == seven || handle(Config{UserHandleSecret: "other"}, "7") == seven {
		t.Error("two handles are the same")
	}
}

// signed returns a passkey and a credential for challenge.
func signed(tb testing.TB, c Config, challenge string) (record, []byte) {
	tb.Helper()
	d := &device.Device{Origin: c.AllowedOrigins[0], SignCount: 1}
	created, err := d.Create([]byte(`{"rp":{"id":"` + c.RelyingPartyID + `"},"user":{"id":"dXNlcg"},"challenge":"` + challenge + `"}`))
	if err != nil {
		tb.Fatal(err)
	}
	parsed, err := protocol.ParseCredentialCreationResponseBytes(created)
	if err != nil {
		tb.Fatal(err)
	}
	credential, err := d.Get([]byte(`{"rpId":"` + c.RelyingPartyID + `","challenge":"` + challenge + `"}`))
	if err != nil {
		tb.Fatal(err)
	}
	data := parsed.Response.AttestationObject.AuthData
	return record{PublicKey: data.AttData.CredentialPublicKey, SignCount: data.Counter, UserHandle: "user"}, credential
}

const testChallenge = "MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY"

var testConfig = Config{RelyingPartyID: "localhost", AllowedOrigins: []string{"http://localhost:8080"}, Timeout: time.Minute}

func TestFrontendWithPath(t *testing.T) {
	stored, credential := signed(t, testConfig, testChallenge)
	assertion, err := protocol.ParseCredentialRequestResponseBytes(credential)
	if err != nil {
		t.Fatal(err)
	}
	c := testConfig
	c.AllowedOrigins = []string{"http://localhost:8080/notes"} // APP_FRONTEND_URL
	if err := c.check(t.Context(), assertion, testChallenge, &stored); err != nil {
		t.Error(err)
	}
}

func FuzzVerify(f *testing.F) {
	logger := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(io.Discard, nil)))
	f.Cleanup(func() { slog.SetDefault(logger) })
	stored, credential := signed(f, testConfig, testChallenge)
	f.Add(credential)
	f.Add([]byte(`{}`))
	f.Fuzz(func(t *testing.T, credential []byte) {
		assertion, err := protocol.ParseCredentialRequestResponseBytes(credential)
		if err != nil {
			return
		}
		// The device never signed this challenge.
		r := stored
		if testConfig.check(context.Background(), assertion, "b3RoZXI", &r) == nil {
			t.Fatalf("accepted %s", credential)
		}
		if r.SignCount != stored.SignCount {
			t.Fatal("a refusal changed the sign count")
		}
	})
}
