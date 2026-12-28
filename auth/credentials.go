package auth

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1" //nolint:gosec // G505: authenticator apps support only SHA-1, and HMAC is safe with it
	"crypto/subtle"
	"database/sql/driver"
	"encoding/base32"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"slices"
	"strings"
	"time"
	"unicode"

	"rsc.io/qr"

	"github.com/go-origo/origo/auth/internal/testhook"
	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/hash"
)

const (
	codePeriod      = 30 // seconds
	secretSize      = 20 // bytes
	recoveryCodes   = 8
	recoveryHalf    = 5 // characters on each side of the dash
	recoveryLetters = "abcdefghijkmnpqrstuvwxyz23456789"

	// What the encrypted values start with, so that one is not taken for another.
	sealedCredentials = "two_factor|"
	sealedSetup       = "two_factor_setup|"
)

// secretText is how authenticator apps write a secret.
var secretText = base32.StdEncoding.WithPadding(base32.NoPadding)

// TwoFactorCredentials are a user's authenticator secret and unused recovery codes, encrypted
// with HASH_KEY. Keep them in a nullable text column called two_factor; a user without
// two-factor authentication has NULL there:
//
//	TwoFactor *auth.TwoFactorCredentials `json:"-"`
//
// They don't encode as JSON, and formatting or logging them shows nothing.
type TwoFactorCredentials struct {
	// stored is the column: "<id>.<ciphertext>". The random ID stays the same as long as the
	// user keeps the authenticator, while the ciphertext changes with every code they use.
	stored string
}

// credentials is what TwoFactorCredentials encrypts.
type credentials struct {
	Secret        []byte   `json:"secret"`
	LastStep      int64    `json:"last_step,omitempty"` // of the last code used, which works once
	RecoveryCodes []string `json:"recovery_codes"`
}

// GenerateTwoFactorCredentials returns the credentials of a new authenticator, for tests and
// seeds. Real users start with EnableTwoFactor.
func GenerateTwoFactorCredentials(ctx context.Context) (*TwoFactorCredentials, error) {
	return newCredentials(ctx, newSecret(), 0)
}

func newCredentials(ctx context.Context, secret []byte, lastStep int64) (*TwoFactorCredentials, error) {
	c := credentials{Secret: secret, LastStep: lastStep, RecoveryCodes: newRecoveryCodes()}
	return c.seal(ctx, rand.Text())
}

func (c credentials) seal(ctx context.Context, id string) (*TwoFactorCredentials, error) {
	sealed, err := seal(ctx, sealedCredentials, c)
	if err != nil {
		return nil, err
	}
	return &TwoFactorCredentials{stored: id + "." + sealed}, nil
}

func (c TwoFactorCredentials) open(ctx context.Context) (credentials, error) {
	_, sealed, _ := strings.Cut(c.stored, ".")
	plain, err := unseal[credentials](ctx, sealedCredentials, sealed)
	if err != nil {
		return plain, fmt.Errorf("auth: the two-factor credentials of a user can't be read: %w", err)
	}
	return plain, nil
}

// id identifies the authenticator.
func (c TwoFactorCredentials) id() string {
	id, _, _ := strings.Cut(c.stored, ".")
	return id
}

// RecoveryCodes returns the recovery codes the user has left: an empty list, never nil,
// when they used all.
func (c TwoFactorCredentials) RecoveryCodes(ctx context.Context) ([]string, error) {
	plain, err := c.open(ctx)
	if err != nil {
		return nil, err
	}
	return append([]string{}, plain.RecoveryCodes...), nil
}

// CurrentCode returns the code an authenticator app shows at core.Now, for tests.
func (c TwoFactorCredentials) CurrentCode(ctx context.Context) (string, error) {
	plain, err := c.open(ctx)
	if err != nil {
		return "", err
	}
	return codeAt(plain.Secret, stepOf(core.Now(ctx))), nil
}

// Scan implements sql.Scanner.
func (c *TwoFactorCredentials) Scan(src any) error {
	switch v := src.(type) {
	case nil:
		c.stored = ""
	case string:
		c.stored = v
	case []byte:
		c.stored = string(v)
	default:
		return fmt.Errorf("auth: a two-factor column holds a %T, not text", src)
	}
	return nil
}

// Value implements driver.Valuer.
func (c TwoFactorCredentials) Value() (driver.Value, error) {
	if c.stored == "" {
		return nil, nil
	}
	return c.stored, nil
}

// MarshalJSON always fails, so that the credentials can't get into a response.
func (TwoFactorCredentials) MarshalJSON() ([]byte, error) {
	return nil, errors.New(`auth: TwoFactorCredentials don't encode as JSON: tag the field json:"-"`)
}

// Format implements fmt.Formatter and shows nothing of the credentials.
func (TwoFactorCredentials) Format(f fmt.State, _ rune) {
	_, _ = io.WriteString(f, "TwoFactorCredentials([redacted])")
}

// LogValue implements slog.LogValuer and shows nothing of the credentials.
func (c TwoFactorCredentials) LogValue() slog.Value { return slog.StringValue(fmt.Sprint(c)) }

// use reports whether code works now and marks it as used. recovery says that it was a
// recovery code.
func (c *credentials) use(now time.Time, code string) (recovery, ok bool) {
	code = bareCode(code)
	if step, matches := matchCode(c.Secret, now, code); matches {
		if step <= c.LastStep {
			return false, false
		}
		c.LastStep = step
		return false, true
	}
	code, found := strings.ToLower(code), -1
	for i, unused := range c.RecoveryCodes {
		if equal(bareCode(unused), code) {
			found = i
		}
	}
	if found < 0 {
		return false, false
	}
	c.RecoveryCodes = slices.Delete(c.RecoveryCodes, found, found+1)
	return true, true
}

// bareCode drops the spaces and dashes that people type or paste with a code.
func bareCode(code string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) || unicode.Is(unicode.Pd, r) {
			return -1
		}
		return r
	}, code)
}

func newSecret() []byte {
	secret := make([]byte, secretSize)
	_, _ = rand.Read(secret)
	return secret
}

func newRecoveryCodes() []string {
	codes := make([]string, recoveryCodes)
	for i := range codes {
		raw := make([]byte, 2*recoveryHalf)
		_, _ = rand.Read(raw)
		for j, b := range raw {
			raw[j] = recoveryLetters[int(b)%len(recoveryLetters)] // 32 letters, so no bias
		}
		codes[i] = string(raw[:recoveryHalf]) + "-" + string(raw[recoveryHalf:])
	}
	return codes
}

func stepOf(t time.Time) int64 { return t.Unix() / codePeriod }

// codeAt is the time-based code of RFC 6238, with the SHA-1 and 6 digits that authenticator
// apps use.
func codeAt(secret []byte, step int64) string {
	mac := hmac.New(sha1.New, secret)
	_ = binary.Write(mac, binary.BigEndian, step)
	sum := mac.Sum(nil)
	offset := sum[len(sum)-1] & 0xf
	number := binary.BigEndian.Uint32(sum[offset:]) & 0x7fffffff
	return fmt.Sprintf("%06d", number%1_000_000)
}

func init() {
	testhook.TwoFactorCode = func(secret string, now time.Time) (string, error) {
		raw, err := secretText.DecodeString(secret)
		return codeAt(raw, stepOf(now)), err
	}
}

// matchCode returns the step of code, which may be the one before or after now.
func matchCode(secret []byte, now time.Time, code string) (step int64, ok bool) {
	for s := stepOf(now) - 1; s <= stepOf(now)+1; s++ {
		if subtle.ConstantTimeCompare([]byte(codeAt(secret, s)), []byte(code)) == 1 {
			step, ok = s, true
		}
	}
	return step, ok
}

// TwoFactorSetup is an authenticator that the user has not confirmed yet. Formatting or
// logging it shows nothing.
type TwoFactorSetup struct {
	secret          []byte
	issuer, account string
}

// pendingSetup is what the session keeps, encrypted, until the user confirms.
type pendingSetup struct {
	Secret  []byte `json:"secret"`
	Account string `json:"account"`
}

// Secret returns the key to type into the app, for a user who can't scan the QR code.
func (s TwoFactorSetup) Secret() string {
	return secretText.EncodeToString(s.secret)
}

// OTPAuthURL returns the otpauth URL that the QR code holds. The app shows
// origo.AppConfig.Name and the TwoFactorAccount of the user.
func (s TwoFactorSetup) OTPAuthURL() string {
	// PathEscape leaves ":", which separates the two, and "&", "=" and "+", which end or
	// change a query value; apps don't all decode the "+" that QueryEscape writes for a space.
	escape := func(s string) string { return strings.ReplaceAll(url.QueryEscape(s), "+", "%20") }
	label, issuer := escape(s.account), ""
	if s.issuer != "" {
		label, issuer = escape(s.issuer)+":"+label, "&issuer="+escape(s.issuer)
	}
	return "otpauth://totp/" + label + "?secret=" + s.Secret() + issuer
}

// QRCodeSVG returns the QR code as an SVG of at least 192 by 192 pixels.
func (s TwoFactorSetup) QRCodeSVG() (string, error) {
	code, err := qr.Encode(s.OTPAuthURL(), qr.M)
	if err != nil {
		return "", fmt.Errorf("auth: the QR code of a two-factor setup: %w", err)
	}
	const border = 4 // the quiet zone scanners need
	size := code.Size + 2*border
	pixels := max(192, 4*size)
	var b strings.Builder
	fmt.Fprintf(&b, `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 %d %[1]d" width="%d" height="%[2]d" shape-rendering="crispEdges"><rect width="100%%" height="100%%" fill="#ffffff"/><path fill="#000000" d="`, size, pixels)
	for y := range code.Size {
		for x := 0; x < code.Size; x++ {
			start := x
			for x < code.Size && code.Black(x, y) {
				x++
			}
			if n := x - start; n > 0 {
				fmt.Fprintf(&b, "M%d %dh%dv1h-%[3]dz", start+border, y+border, n)
			}
		}
	}
	b.WriteString(`"/></svg>`)
	return b.String(), nil
}

// Format implements fmt.Formatter and shows nothing of the setup.
func (TwoFactorSetup) Format(f fmt.State, _ rune) {
	_, _ = io.WriteString(f, "TwoFactorSetup([redacted])")
}

// LogValue implements slog.LogValuer and shows nothing of the setup.
func (s TwoFactorSetup) LogValue() slog.Value { return slog.StringValue(fmt.Sprint(s)) }

// seal encrypts v as JSON. purpose keeps the kinds of values apart.
func seal(ctx context.Context, purpose string, v any) (string, error) {
	plain, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	sealed, err := hash.Encrypt(ctx, append([]byte(purpose), plain...))
	return base64.RawURLEncoding.EncodeToString(sealed), err
}

func unseal[T any](ctx context.Context, purpose, sealed string) (T, error) {
	var v T
	raw, err := base64.RawURLEncoding.DecodeString(sealed)
	if err != nil {
		return v, hash.ErrDecrypt
	}
	plain, err := hash.Decrypt(ctx, raw)
	if err != nil {
		return v, err
	}
	value, ok := strings.CutPrefix(string(plain), purpose)
	if !ok {
		return v, hash.ErrDecrypt
	}
	err = json.Unmarshal([]byte(value), &v)
	return v, err
}
