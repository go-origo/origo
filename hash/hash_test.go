package hash_test

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"strings"
	"testing"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/hash"
	"github.com/go-origo/origo/internal/channel"
)

// fast is the cheapest configuration New accepts.
var fast = map[string]string{"HASH_ARGON2_MEMORY": "8", "HASH_ARGON2_TIME": "1", "HASH_ARGON2_THREADS": "1", "HASH_BCRYPT_COST": "4"}

func newKey(t *testing.T) string {
	t.Helper()
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	return base64.StdEncoding.EncodeToString(b)
}

// run builds an app with env and runs f inside a command, where hash reads its state.
func run(t *testing.T, env map[string]string, f func(ctx context.Context)) error {
	t.Helper()
	vars := map[string]string{}
	for k, v := range fast {
		vars[k] = v
	}
	for k, v := range env {
		vars[k] = v
	}
	var cmd *core.Command[core.NoInput, core.NoOutput]
	_, err := origo.New(origo.Options[core.App]{
		Env: origo.NewEnv(vars),
		Register: func(app *core.App) {
			cmd = app.Command(func(ctx context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
				f(ctx)
				return core.NoOutput{}, nil
			})
		},
	})
	if err != nil {
		return err
	}
	_, err = cmd.Call(t.Context(), core.NoInput{})
	return err
}

func TestPasswords(t *testing.T) {
	for _, driver := range []string{"argon2id", "bcrypt"} {
		t.Run(driver, func(t *testing.T) {
			err := run(t, map[string]string{"HASH_DRIVER": driver}, func(ctx context.Context) {
				h, err := hash.Make(ctx, "s3cret")
				if err != nil {
					t.Fatal(err)
				}
				if ok, err := hash.Check(ctx, "s3cret", h); !ok || err != nil {
					t.Errorf("Check(right) = %v, %v", ok, err)
				}
				if ok, err := hash.Check(ctx, "wrong", h); ok || err != nil {
					t.Errorf("Check(wrong) = %v, %v", ok, err)
				}
				if again, _ := hash.Make(ctx, "s3cret"); again == h {
					t.Error("two hashes of the same password are equal: the salt isn't random")
				}
				if r, err := hash.NeedsRehash(ctx, h); r || err != nil {
					t.Errorf("NeedsRehash(fresh) = %v, %v", r, err)
				}
			})
			if err != nil {
				t.Fatal(err)
			}
		})
	}
}

// TestRehashAcrossDrivers covers migrating stored bcrypt hashes to argon2id:
// the old hash still checks and is reported for rehashing.
func TestRehashAcrossDrivers(t *testing.T) {
	var old string
	if err := run(t, map[string]string{"HASH_DRIVER": "bcrypt"}, func(ctx context.Context) {
		old, _ = hash.Make(ctx, "pw")
	}); err != nil {
		t.Fatal(err)
	}
	if err := run(t, nil, func(ctx context.Context) {
		if ok, err := hash.Check(ctx, "pw", old); !ok || err != nil {
			t.Errorf("argon2id app can't check a bcrypt hash: %v, %v", ok, err)
		}
		if r, _ := hash.NeedsRehash(ctx, old); !r {
			t.Error("bcrypt hash isn't reported for rehash under argon2id")
		}
	}); err != nil {
		t.Fatal(err)
	}
	var fresh string
	if err := run(t, nil, func(ctx context.Context) { fresh, _ = hash.Make(ctx, "pw") }); err != nil {
		t.Fatal(err)
	}
	if err := run(t, map[string]string{"HASH_ARGON2_TIME": "3"}, func(ctx context.Context) {
		if r, _ := hash.NeedsRehash(ctx, fresh); !r {
			t.Error("argon2id hash with other parameters isn't reported for rehash")
		}
	}); err != nil {
		t.Fatal(err)
	}
}

func TestCheckRejectsMalformedHashes(t *testing.T) {
	if err := run(t, nil, func(ctx context.Context) {
		for _, h := range []string{
			"", "plain", "$argon2id$v=19$m=64,t=1,p=1$$", "$argon2id$v=18$m=64,t=1,p=1$c2FsdA$a2V5",
			"$argon2id$v=19$m=999999999,t=1,p=1$c2FsdA$a2V5", "$argon2i$v=19$m=64,t=1,p=1$c2FsdA$a2V5",
		} {
			if ok, err := hash.Check(ctx, "pw", h); ok || err == nil {
				t.Errorf("Check(%q) = %v, %v; want an error", h, ok, err)
			}
		}
	}); err != nil {
		t.Fatal(err)
	}
}

// A stored hash must not choose how long Check keeps a CPU busy. Without the
// bounds these would run for minutes to days.
func TestCheckRejectsExpensiveHashes(t *testing.T) {
	if err := run(t, nil, func(ctx context.Context) {
		for _, h := range []string{
			"$argon2id$v=19$m=8,t=4000000,p=1$c2FsdA$a2V5",
			"$argon2id$v=19$m=8,t=65,p=1$c2FsdA$a2V5",
			"$argon2id$v=19$m=4194304,t=5,p=1$c2FsdA$a2V5", // above the memory times passes budget
			"$2a$19$abcdefghijklmnopqrstuuJ6M6vZ1pD6c1o3v8x8eGQf7oM3uQ1zW",
			"$2a$31$abcdefghijklmnopqrstuuJ6M6vZ1pD6c1o3v8x8eGQf7oM3uQ1zW",
		} {
			if ok, err := hash.Check(ctx, "pw", h); ok || err == nil {
				t.Errorf("Check(%q) = %v, %v; want an error", h, ok, err)
			}
		}
		// The bound itself is accepted: a mismatch, not an error.
		if ok, err := hash.Check(ctx, "pw", "$argon2id$v=19$m=8,t=64,p=1$c2FsdA$a2V5"); ok || err != nil {
			t.Errorf("Check with t=64 = %v, %v; want a mismatch", ok, err)
		}
	}); err != nil {
		t.Fatal(err)
	}
}

func TestEncryptWithKeyRotation(t *testing.T) {
	oldKey, newKey := newKey(t), newKey(t)
	var sealed []byte
	if err := run(t, map[string]string{"HASH_KEY": oldKey}, func(ctx context.Context) {
		var err error
		if sealed, err = hash.Encrypt(ctx, []byte("hello")); err != nil {
			t.Fatal(err)
		}
	}); err != nil {
		t.Fatal(err)
	}
	if err := run(t, map[string]string{"HASH_KEY": newKey, "HASH_PREVIOUS_KEYS": oldKey}, func(ctx context.Context) {
		if got, err := hash.Decrypt(ctx, sealed); err != nil || string(got) != "hello" {
			t.Errorf("Decrypt with a previous key = %q, %v", got, err)
		}
		tampered := append([]byte(nil), sealed...)
		tampered[len(tampered)-1] ^= 1
		if _, err := hash.Decrypt(ctx, tampered); !errors.Is(err, hash.ErrDecrypt) {
			t.Errorf("Decrypt(tampered) error = %v, want ErrDecrypt", err)
		}
	}); err != nil {
		t.Fatal(err)
	}
	if err := run(t, map[string]string{"HASH_KEY": newKey}, func(ctx context.Context) {
		if _, err := hash.Decrypt(ctx, sealed); !errors.Is(err, hash.ErrDecrypt) {
			t.Errorf("Decrypt with a dropped key error = %v, want ErrDecrypt", err)
		}
	}); err != nil {
		t.Fatal(err)
	}
	if err := run(t, nil, func(ctx context.Context) {
		if _, err := hash.Encrypt(ctx, nil); !errors.Is(err, hash.ErrNoKey) {
			t.Errorf("Encrypt without HASH_KEY error = %v, want ErrNoKey", err)
		}
	}); err != nil {
		t.Fatal(err)
	}
}

// TestBadConfigFailsAtStartup checks that New fails, instead of the first call.
func TestBadConfigFailsAtStartup(t *testing.T) {
	for name, env := range map[string]map[string]string{
		"driver":         {"HASH_DRIVER": "md5"},
		"bcrypt cost":    {"HASH_BCRYPT_COST": "3"},
		"argon2 time":    {"HASH_ARGON2_TIME": "0"},
		"argon2 passes":  {"HASH_ARGON2_TIME": "65"},
		"argon2 work":    {"HASH_ARGON2_MEMORY": "4194304", "HASH_ARGON2_TIME": "5"},
		"bcrypt too big": {"HASH_BCRYPT_COST": "19"},
		"argon2 threads": {"HASH_ARGON2_THREADS": "0"},
		"argon2 memory":  {"HASH_ARGON2_MEMORY": "7"},
		"memory/thread":  {"HASH_ARGON2_THREADS": "4", "HASH_ARGON2_MEMORY": "31"},
		"short key":      {"HASH_KEY": base64.StdEncoding.EncodeToString([]byte("short"))},
		"bad base64 key": {"HASH_KEY": "not base64!"},
		"previous alone": {"HASH_PREVIOUS_KEYS": newKey(t)},
	} {
		t.Run(name, func(t *testing.T) {
			err := run(t, env, func(context.Context) { t.Error("command ran with a bad configuration") })
			if err == nil || !strings.Contains(err.Error(), "HASH_") {
				t.Fatalf("New error = %v, want one naming the HASH_ variable", err)
			}
		})
	}
}

func TestOutsideAnInvocation(t *testing.T) {
	if _, err := hash.Make(context.Background(), "pw"); err == nil {
		t.Fatal("Make outside a command succeeded")
	}
}

func TestConfigureOverridesEnv(t *testing.T) {
	var cmd *core.Command[core.NoInput, string]
	_, err := origo.New(origo.Options[core.App]{
		Env: origo.NewEnv(fast),
		Configure: func(cfg *origo.Config, _ *origo.Env) {
			origo.Section[hash.Config](cfg).Driver = hash.Bcrypt
		},
		Register: func(app *core.App) {
			cmd = app.Command(func(ctx context.Context, _ core.NoInput) (string, core.NoErrors) {
				h, _ := hash.Make(ctx, "pw")
				return h, nil
			})
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	h, _ := cmd.Call(t.Context(), core.NoInput{})
	if !strings.HasPrefix(h, "$2a$") {
		t.Fatalf("hash %q isn't bcrypt", h)
	}
}

func TestStrongDefaults(t *testing.T) {
	var cmd *core.Command[core.NoInput, string]
	if _, err := origo.New(origo.Options[core.App]{
		Env: origo.NewEnv(nil),
		Register: func(app *core.App) {
			cmd = app.Command(func(ctx context.Context, _ core.NoInput) (string, core.NoErrors) {
				h, _ := hash.Make(ctx, "pw")
				return h, nil
			})
		},
	}); err != nil {
		t.Fatal(err)
	}
	h, _ := cmd.Call(t.Context(), core.NoInput{})
	if !strings.HasPrefix(h, "$argon2id$v=19$m=65536,t=3,p=4$") {
		t.Fatalf("default hash %q isn't argon2id with the RFC 9106 parameters", h)
	}
}

type keyed struct {
	core.Core[keyed]
	Extension
}

// Extension is a package of origo that asks for the key when the app starts.
type Extension struct {
	core.Ext[keyed]
	has *bool
}

func (e Extension) Setup(app *core.App) (err error) {
	*e.has, err = hash.HasKey(channel.Key{}, app)
	return err
}

func TestHasKey(t *testing.T) {
	for key, want := range map[string]bool{"": false, newKey(t): true} {
		has := !want
		if _, err := origo.New(origo.Options[keyed]{
			App: keyed{Extension: Extension{has: &has}}, Env: origo.NewEnv(map[string]string{"HASH_KEY": key}),
		}); err != nil || has != want {
			t.Errorf("HasKey = %v, %v, want %v", has, err, want)
		}
	}
}

func TestMAC(t *testing.T) {
	first, second := newKey(t), newKey(t)
	mac := func(env map[string]string, message string) (value string) {
		t.Helper()
		if err := run(t, env, func(ctx context.Context) {
			sum, err := hash.MAC(channel.Key{}, ctx, message)
			if err != nil || len(sum) != 32 {
				t.Errorf("MAC = %x, %v", sum, err)
			}
			value = string(sum)
		}); err != nil {
			t.Fatal(err)
		}
		return value
	}
	want := mac(map[string]string{"HASH_KEY": first}, "a")
	if got := mac(map[string]string{"HASH_KEY": first, "HASH_PREVIOUS_KEYS": second}, "a"); got != want {
		t.Error("the same key and message gave another value")
	}
	for _, other := range []string{mac(map[string]string{"HASH_KEY": first}, "b"), mac(map[string]string{"HASH_KEY": second, "HASH_PREVIOUS_KEYS": first}, "a")} {
		if other == want {
			t.Error("another key or message gave the same value")
		}
	}
	if err := run(t, nil, func(ctx context.Context) {
		if _, err := hash.MAC(channel.Key{}, ctx, "a"); !errors.Is(err, hash.ErrNoKey) {
			t.Errorf("MAC without HASH_KEY error = %v, want ErrNoKey", err)
		}
	}); err != nil {
		t.Fatal(err)
	}
}
