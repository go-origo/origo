// Package hash hashes passwords and encrypts small values for origo apps.
//
// Importing the package registers it as an origo module: New and Run configure
// it from the HASH_* environment variables and fail at startup on a bad value.
// Commands then call the package functions with their ctx:
//
//	hashed, err := hash.Make(ctx, in.Password)
//	ok, err := hash.Check(ctx, in.Password, user.PasswordHash)
//
// Passwords use argon2id by default, or bcrypt. The defaults are strong (RFC 9106
// argon2id with 64 MiB, bcrypt cost 12). Cheap values are accepted, so tests can use
// them. Costs are capped, in the configuration and in stored hashes, so that no hash
// can keep Check busy for hours: argon2id takes at most 4 GiB of memory, 64 passes
// and 16 GiB of memory times passes, and bcrypt cost 18. Check accepts both formats, and
// NeedsRehash reports hashes made with another driver or other parameters, so
// stored hashes can be upgraded at the next successful login.
//
// Encrypt and Decrypt use AES-256-GCM with HASH_KEY. Older keys listed in
// HASH_PREVIOUS_KEYS still decrypt, which allows key rotation. A model field of
// type Encrypted does both for a database column.
package hash

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"

	"golang.org/x/crypto/argon2"
	"golang.org/x/crypto/bcrypt"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/channel"
)

// Driver is the algorithm Make uses.
type Driver string

// Drivers accepted by HASH_DRIVER.
const (
	Argon2id Driver = "argon2id"
	Bcrypt   Driver = "bcrypt"
)

// Config is the hash module configuration. Each field has an environment
// variable, shown in its comment. Override it in bootstrap with
// origo.Section[hash.Config](cfg).
type Config struct {
	// Driver is the algorithm Make uses (HASH_DRIVER). Check accepts both.
	Driver Driver
	Argon2 Argon2Config
	Bcrypt BcryptConfig
	// Key is a base64-encoded 32-byte key for Encrypt and Decrypt (HASH_KEY).
	// Without it, Encrypt and Decrypt return ErrNoKey.
	Key string
	// PreviousKeys are older keys that Decrypt still accepts (HASH_PREVIOUS_KEYS, comma-separated).
	PreviousKeys []string
}

// Argon2Config holds the argon2id cost parameters.
type Argon2Config struct {
	// Memory in KiB, at least 8 per thread, at most 4 GiB (HASH_ARGON2_MEMORY).
	Memory int
	// Time is the number of passes, 1 to 64 (HASH_ARGON2_TIME). Memory times Time
	// is at most 16 GiB.
	Time int
	// Threads is the parallelism, 1 to 255 (HASH_ARGON2_THREADS).
	Threads int
}

// BcryptConfig holds the bcrypt cost parameter.
type BcryptConfig struct {
	// Cost is the work factor, 4 to 18 (HASH_BCRYPT_COST).
	Cost int
}

// ErrNoKey is returned by Encrypt and Decrypt when HASH_KEY is not set.
var ErrNoKey = errors.New("hash: HASH_KEY is not set")

// ErrDecrypt is returned by Decrypt for a value that no configured key opens.
var ErrDecrypt = errors.New("hash: the value can't be decrypted")

var module = origo.Register(origo.Module[Config, *hasher]{
	Name:    "hash",
	Default: defaults,
	Env: func(c *Config, env *origo.Env) {
		c.Driver = Driver(env.String("DRIVER", string(c.Driver)))
		c.Argon2.Memory = env.Int("ARGON2_MEMORY", c.Argon2.Memory)
		c.Argon2.Time = env.Int("ARGON2_TIME", c.Argon2.Time)
		c.Argon2.Threads = env.Int("ARGON2_THREADS", c.Argon2.Threads)
		c.Bcrypt.Cost = env.Int("BCRYPT_COST", c.Bcrypt.Cost)
		c.Key = env.String("KEY", c.Key)
		if keys := env.List("PREVIOUS_KEYS"); keys != nil {
			c.PreviousKeys = keys
		}
	},
	Start:  newHasher,
	Deploy: deploy,
})

// defaults is the module's default configuration. deploy compares with it:
// cheaper costs are fine in tests but weaken stored hashes in production.
var defaults = Config{
	Driver: Argon2id,
	// The second recommended option of RFC 9106.
	Argon2: Argon2Config{Memory: 64 * 1024, Time: 3, Threads: 4},
	Bcrypt: BcryptConfig{Cost: 12},
}

// deploy reports costs below the defaults for the driver in use. Its messages
// name the defaults, never the configured values.
func deploy(c Config) []string {
	var warns []string
	if c.Key == "" {
		warns = append(warns, "HASH_KEY is not set: Encrypt fails, and with it a login of origo/auth with remember")
	}
	switch c.Driver {
	case Argon2id:
		d := defaults.Argon2
		if c.Argon2.Memory < d.Memory {
			warns = append(warns, fmt.Sprintf("HASH_ARGON2_MEMORY is below the default of %d KiB (RFC 9106): password hashes are cheaper to crack", d.Memory))
		}
		if c.Argon2.Time < d.Time {
			warns = append(warns, fmt.Sprintf("HASH_ARGON2_TIME is below the default of %d: password hashes are cheaper to crack", d.Time))
		}
	case Bcrypt:
		if c.Bcrypt.Cost < defaults.Bcrypt.Cost {
			warns = append(warns, fmt.Sprintf("HASH_BCRYPT_COST is below the default of %d: password hashes are cheaper to crack", defaults.Bcrypt.Cost))
		}
	}
	return warns
}

// Make hashes password with the configured driver.
func Make(ctx context.Context, password string) (string, error) {
	h, err := module.From(ctx)
	if err != nil {
		return "", err
	}
	return h.make(password)
}

// Check reports whether password matches hashed, made by either driver. It
// returns an error only for a hash it can't read.
func Check(ctx context.Context, password, hashed string) (bool, error) {
	if _, err := module.From(ctx); err != nil {
		return false, err
	}
	return check(password, hashed)
}

// NeedsRehash reports whether hashed was made with another driver or other
// parameters than the current configuration.
func NeedsRehash(ctx context.Context, hashed string) (bool, error) {
	h, err := module.From(ctx)
	if err != nil {
		return false, err
	}
	return h.needsRehash(hashed)
}

// Encrypt seals plaintext with HASH_KEY. The result is authenticated: Decrypt
// rejects any change to it.
func Encrypt(ctx context.Context, plaintext []byte) ([]byte, error) {
	h, err := module.From(ctx)
	if err != nil {
		return nil, err
	}
	return h.encrypt(plaintext)
}

// Decrypt opens a value made by Encrypt with HASH_KEY or one of HASH_PREVIOUS_KEYS.
func Decrypt(ctx context.Context, ciphertext []byte) ([]byte, error) {
	h, err := module.From(ctx)
	if err != nil {
		return nil, err
	}
	plaintext, _, err := h.decrypt(ciphertext)
	return plaintext, err
}

// MAC returns the HMAC-SHA256 of message under HASH_KEY, for the packages of origo that
// need the same value for a message every time, such as origo/auth/passkeys. Start message
// with what the value is for. Another HASH_KEY gives another value: previous keys play no
// part.
func MAC(_ channel.Key, ctx context.Context, message string) ([]byte, error) {
	h, err := module.From(ctx)
	if err != nil {
		return nil, err
	}
	if h.key == nil {
		return nil, ErrNoKey
	}
	mac := hmac.New(sha256.New, h.key)
	mac.Write([]byte(message))
	return mac.Sum(nil), nil
}

// HasKey reports whether app has HASH_KEY, for the packages of origo that do not work
// without MAC and say so when the app starts.
func HasKey(_ channel.Key, app *core.App) (bool, error) {
	h, err := module.Of(app)
	if err != nil {
		return false, err
	}
	return h.key != nil, nil
}

type hasher struct {
	cfg     Config
	key     []byte        // HASH_KEY, or nil
	aeads   []cipher.AEAD // current key first
	argon2P argon2Params
}

type argon2Params struct {
	memory  uint32
	time    uint32
	threads uint8
}

func newHasher(cfg Config) (*hasher, error) {
	var errs []error
	if cfg.Driver != Argon2id && cfg.Driver != Bcrypt {
		errs = append(errs, fmt.Errorf("HASH_DRIVER is %q: use argon2id or bcrypt", cfg.Driver))
	}
	if c := cfg.Bcrypt.Cost; c < bcrypt.MinCost || c > maxBcryptCost {
		errs = append(errs, fmt.Errorf("HASH_BCRYPT_COST is %d: use %d to %d", c, bcrypt.MinCost, maxBcryptCost))
	}
	a := cfg.Argon2
	if a.Threads < 1 || a.Threads > 255 {
		errs = append(errs, fmt.Errorf("HASH_ARGON2_THREADS is %d: use 1 to 255", a.Threads))
	}
	if a.Time < 1 || a.Time > maxArgon2Time {
		errs = append(errs, fmt.Errorf("HASH_ARGON2_TIME is %d: use 1 to %d", a.Time, maxArgon2Time))
	}
	if minMemory := 8 * max(a.Threads, 1); a.Memory < minMemory || a.Memory > maxArgon2Memory {
		errs = append(errs, fmt.Errorf("HASH_ARGON2_MEMORY is %d KiB: use %d to %d", a.Memory, minMemory, maxArgon2Memory))
	}
	if a.Time >= 1 && a.Memory > maxArgon2Work/a.Time {
		errs = append(errs, fmt.Errorf("HASH_ARGON2_MEMORY times HASH_ARGON2_TIME is above %d KiB: lower one of them", maxArgon2Work))
	}
	h := &hasher{cfg: cfg}
	if cfg.Key != "" {
		a, key, err := newAEAD(cfg.Key)
		if err != nil {
			errs = append(errs, fmt.Errorf("HASH_KEY: %w", err))
		}
		h.key = key
		h.aeads = append(h.aeads, a)
	} else if len(cfg.PreviousKeys) > 0 {
		errs = append(errs, errors.New("HASH_PREVIOUS_KEYS is set without HASH_KEY"))
	}
	for i, k := range cfg.PreviousKeys {
		a, _, err := newAEAD(k)
		if err != nil {
			errs = append(errs, fmt.Errorf("HASH_PREVIOUS_KEYS[%d]: %w", i, err))
		}
		h.aeads = append(h.aeads, a)
	}
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	h.argon2P = argon2Params{memory: uint32(a.Memory), time: uint32(a.Time), threads: uint8(a.Threads)} //nolint:gosec // G115: ranges checked above
	return h, nil
}

func newAEAD(key string) (a cipher.AEAD, raw []byte, err error) {
	raw, err = base64.StdEncoding.DecodeString(key)
	if err != nil || len(raw) != 32 {
		return nil, nil, errors.New("must be 32 bytes in standard base64 (openssl rand -base64 32)")
	}
	block, err := aes.NewCipher(raw)
	if err != nil {
		return nil, nil, err
	}
	a, err = cipher.NewGCM(block)
	return a, raw, err
}

func (h *hasher) make(password string) (string, error) {
	if h.cfg.Driver == Bcrypt {
		b, err := bcrypt.GenerateFromPassword([]byte(password), h.cfg.Bcrypt.Cost)
		return string(b), err
	}
	salt := make([]byte, 16)
	_, _ = rand.Read(salt)
	p := h.argon2P
	key := argon2.IDKey([]byte(password), salt, p.time, p.memory, p.threads, 32)
	return fmt.Sprintf("$argon2id$v=%d$m=%d,t=%d,p=%d$%s$%s", argon2.Version, p.memory, p.time, p.threads,
		base64.RawStdEncoding.EncodeToString(salt), base64.RawStdEncoding.EncodeToString(key)), nil
}

func check(password, hashed string) (bool, error) {
	if isBcrypt(hashed) {
		cost, err := bcrypt.Cost([]byte(hashed))
		if err != nil {
			return false, err
		}
		if cost > maxBcryptCost {
			return false, errFormat
		}
		err = bcrypt.CompareHashAndPassword([]byte(hashed), []byte(password))
		if errors.Is(err, bcrypt.ErrMismatchedHashAndPassword) {
			return false, nil
		}
		return err == nil, err
	}
	p, salt, key, err := parseArgon2(hashed)
	if err != nil {
		return false, err
	}
	got := argon2.IDKey([]byte(password), salt, p.time, p.memory, p.threads, uint32(len(key))) //nolint:gosec // G115: parseArgon2 caps len(key) at 64
	return subtle.ConstantTimeCompare(got, key) == 1, nil
}

func (h *hasher) needsRehash(hashed string) (bool, error) {
	if isBcrypt(hashed) {
		cost, err := bcrypt.Cost([]byte(hashed))
		if err != nil {
			return false, err
		}
		return h.cfg.Driver != Bcrypt || cost != h.cfg.Bcrypt.Cost, nil
	}
	p, _, _, err := parseArgon2(hashed)
	if err != nil {
		return false, err
	}
	return h.cfg.Driver != Argon2id || p != h.argon2P, nil
}

func isBcrypt(hashed string) bool {
	return strings.HasPrefix(hashed, "$2a$") || strings.HasPrefix(hashed, "$2b$") || strings.HasPrefix(hashed, "$2y$")
}

var errFormat = errors.New("hash: unknown hash format")

// The costs a stored hash can make Check spend. Check ignores ctx, so without them
// one hash could hold a CPU long after the client left.
const (
	maxArgon2Memory = 4 << 20             // KiB: 4 GiB
	maxArgon2Time   = 64                  // passes
	maxArgon2Work   = 4 * maxArgon2Memory // KiB of memory times passes
	maxBcryptCost   = 18                  // each step doubles the time
)

// parseArgon2 reads the PHC string $argon2id$v=19$m=..,t=..,p=..$salt$key.
func parseArgon2(hashed string) (argon2Params, []byte, []byte, error) {
	var p argon2Params
	parts := strings.Split(hashed, "$")
	if len(parts) != 6 || parts[0] != "" || parts[1] != "argon2id" {
		return p, nil, nil, errFormat
	}
	var version int
	if _, err := fmt.Sscanf(parts[2], "v=%d", &version); err != nil || version != argon2.Version {
		return p, nil, nil, errFormat
	}
	if _, err := fmt.Sscanf(parts[3], "m=%d,t=%d,p=%d", &p.memory, &p.time, &p.threads); err != nil ||
		p.time == 0 || p.time > maxArgon2Time || p.threads == 0 ||
		p.memory < 8*uint32(p.threads) || p.memory > maxArgon2Memory || p.memory > maxArgon2Work/p.time {
		return p, nil, nil, errFormat
	}
	salt, err := base64.RawStdEncoding.DecodeString(parts[4])
	if err != nil || len(salt) == 0 {
		return p, nil, nil, errFormat
	}
	key, err := base64.RawStdEncoding.DecodeString(parts[5])
	if err != nil || len(key) == 0 || len(key) > 64 {
		return p, nil, nil, errFormat
	}
	return p, salt, key, nil
}

// Ciphertext layout: version byte, 12-byte nonce, then the GCM output.
const cipherVersion = 1

func (h *hasher) encrypt(plaintext []byte) ([]byte, error) {
	if len(h.aeads) == 0 {
		return nil, ErrNoKey
	}
	a := h.aeads[0]
	nonce := make([]byte, a.NonceSize())
	_, _ = rand.Read(nonce)
	out := make([]byte, 0, 1+len(nonce)+len(plaintext)+a.Overhead())
	out = append(append(out, cipherVersion), nonce...)
	return a.Seal(out, nonce, plaintext, out[:1]), nil
}

// decrypt also reports whether a previous key opened ciphertext.
func (h *hasher) decrypt(ciphertext []byte) ([]byte, bool, error) {
	if len(h.aeads) == 0 {
		return nil, false, ErrNoKey
	}
	for i, a := range h.aeads {
		n := 1 + a.NonceSize()
		if len(ciphertext) < n+a.Overhead() || ciphertext[0] != cipherVersion {
			return nil, false, ErrDecrypt
		}
		if plain, err := a.Open(nil, ciphertext[1:n], ciphertext[n:], ciphertext[:1]); err == nil {
			return plain, i > 0, nil
		}
	}
	return nil, false, ErrDecrypt
}
