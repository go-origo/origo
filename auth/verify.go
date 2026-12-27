package auth

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"strconv"
	"strings"
	"time"

	"github.com/go-origo/origo/cache"
	"github.com/go-origo/origo/core"
	db "github.com/go-origo/origo/database"
	"github.com/go-origo/origo/hash"
	"github.com/go-origo/origo/internal/channel"
)

const (
	// verifySealedAs starts what an email verification token encrypts, so that another
	// value encrypted with HASH_KEY, such as a remember cookie, is not taken for one.
	verifySealedAs = "verify_email|"
	// verifyThrottle is the name of the limit of verification requests in the cache.
	verifyThrottle = "email_verification"

	verifyThrottled = "Too many verification attempts. Please try again in %d seconds."
	verifyInvalid   = "This email verification token is invalid."
)

// EmailVerificationConfig configures SendEmailVerification and VerifyEmail.
type EmailVerificationConfig struct {
	// TTL is how long a token works: 60 minutes by default, and at least a second.
	TTL time.Duration
	// Throttle is how long a user waits between two requests for a token: 60 seconds by
	// default, and at least a second.
	Throttle time.Duration
	// DisableThrottle turns that wait off.
	DisableThrottle bool
}

func (c EmailVerificationConfig) validate() error {
	var errs []error
	if c.TTL < 0 {
		errs = append(errs, errors.New("EmailVerification.TTL must not be negative"))
	}
	if c.Throttle < 0 {
		errs = append(errs, errors.New("EmailVerification.Throttle must not be negative: set DisableThrottle to turn it off"))
	}
	return errors.Join(errs...)
}

func (c EmailVerificationConfig) withDefaults() EmailVerificationConfig {
	if c.TTL <= 0 {
		c.TTL = time.Hour
	}
	if c.Throttle <= 0 {
		c.Throttle = time.Minute
	}
	c.TTL, c.Throttle = max(c.TTL, time.Second), max(c.Throttle, time.Second)
	return c
}

// emailVerification is the encrypted payload of an email verification token.
type emailVerification struct {
	ID        string `json:"id"`
	EmailHash string `json:"email_hash"`
	Expires   int64  `json:"expires"` // UnixMicro
}

// normalizeVerificationEmail normalizes an email address for verification token binding:
// trims surrounding whitespace and lowercases without folding distinct Unicode characters.
func normalizeVerificationEmail(email string) string {
	return strings.ToLower(strings.TrimSpace(email))
}

// SendEmailVerification makes a time-limited, encrypted verification token for user and
// gives it to deliver, which sends it, such as in the link of a mail. It needs HASH_KEY
// (and accepts HASH_PREVIOUS_KEYS on rotation).
//
//	err := auth.SendEmailVerification(ctx, &in.User, func(ctx context.Context, user *models.User, token string) error {
//		return mail.To(user).Queued(ctx, mails.VerifyEmail{Token: token})
//	})
//
// For a user whose email is already verified, it returns nil without calling deliver or
// consuming a throttle attempt. A user waits EmailVerificationConfig.Throttle between
// requests; a request that comes too early gets a limited error (HTTP 429 with
// Retry-After). When deliver fails, the limit is cleared and its error returned, so the
// user may ask again at once.
func SendEmailVerification[U Verifiable](ctx context.Context, user *U, deliver func(ctx context.Context, user *U, token string) error) error {
	if user == nil {
		return errors.New("auth: SendEmailVerification needs a user, not nil")
	}
	if deliver == nil {
		return errors.New("auth: SendEmailVerification needs a function that delivers the token, not nil")
	}
	st, err := module.From(ctx)
	if err != nil {
		return err
	}
	if _, err := usersOf[U](ctx); err != nil {
		return err
	}
	if (*user).EmailVerified() {
		return nil
	}
	id := (*user).AuthIdentifier()
	if id == "" {
		return errors.New("auth: SendEmailVerification needs a user with an identifier")
	}
	email := strings.TrimSpace((*user).EmailForVerification())
	if email == "" {
		return errors.New("auth: SendEmailVerification needs a user with an email address")
	}
	// Seal before counting a throttle attempt so a missing HASH_KEY never consumes one.
	token, err := sealVerification(ctx, st, id, email)
	if err != nil {
		return err
	}
	if !st.cfg.EmailVerification.DisableThrottle {
		err = cache.Hit(ctx, verifyThrottle, id, cache.Limit{Max: 1, Per: st.cfg.EmailVerification.Throttle})
		if e, ok := errors.AsType[cache.TooManyAttempts](err); ok {
			seconds := max(e.RetryAfter, 1)
			dispatch(ctx, EmailVerificationThrottled{
				UserID:     id,
				Email:      email,
				IP:         clientIP(ctx),
				RetryAfter: time.Duration(seconds) * time.Second,
			})
			core.SetResponseHeader(ctx, "Retry-After", strconv.Itoa(seconds))
			return core.ChannelError(channel.Key{}, core.CategoryLimited, "email_verification_throttled", fmt.Sprintf(verifyThrottled, seconds))
		}
		if err != nil {
			return err
		}
	}
	if err := deliver(ctx, user, token); err != nil {
		if !st.cfg.EmailVerification.DisableThrottle {
			clean, cancel := context.WithTimeout(context.WithoutCancel(ctx), checkTimeout)
			defer cancel()
			if cerr := cache.Clear(clean, verifyThrottle, id); cerr != nil {
				slog.ErrorContext(ctx, "auth: clear the limit of email verifications", "error", cerr)
			}
		}
		return err
	}
	dispatch(ctx, EmailVerificationSent[U]{User: *user})
	return nil
}

// VerifyEmail verifies the email address of the user token was made for and returns the
// user. For a wrong, expired, or mismatched token, it returns a validation error on
// "token": "This email verification token is invalid."
//
// The token binds both the user ID and the trimmed, lowercased email address (without
// folding distinct Unicode characters), so changing the email address invalidates older
// links. If a user is logged in on ctx, token must belong to them; otherwise VerifyEmail
// looks up the user from token, so a link works both behind WithAuth and on a Public
// route. Calling VerifyEmail for a user who is already verified returns the user without
// dispatching EmailVerified again.
//
// In a database transaction of the caller, EmailVerified is dispatched once it commits.
func VerifyEmail[U Verifiable](ctx context.Context, token string) (*U, error) {
	if _, err := module.From(ctx); err != nil {
		return nil, err
	}
	users, err := usersOf[U](ctx)
	if err != nil {
		return nil, err
	}
	verifier, ok := users.(EmailVerifier[U])
	if !ok {
		return nil, fmt.Errorf("auth: %T does not implement auth.EmailVerifier[%v]", users, reflect.TypeFor[U]())
	}
	p, valid, err := openVerification(ctx, token)
	if err != nil {
		return nil, err
	}
	if !valid {
		return nil, invalidField("token", verifyInvalid)
	}
	if loggedIn := ID(ctx); loggedIn != "" && loggedIn != p.ID {
		return nil, invalidField("token", verifyInvalid)
	}
	user, err := users.Find(ctx, p.ID)
	if err != nil {
		return nil, err
	}
	if user == nil || !equal(p.EmailHash, hashToken(normalizeVerificationEmail((*user).EmailForVerification()))) {
		return nil, invalidField("token", verifyInvalid)
	}
	g, _ := find(ctx).(*guard[U])
	if (*user).EmailVerified() {
		if g != nil {
			verified := *user
			if err := db.AfterCommit(ctx, func(context.Context) error {
				g.refresh(&verified)
				return nil
			}); err != nil {
				return nil, err
			}
		}
		return user, nil
	}
	updated, err := verifier.MarkEmailVerified(ctx, user, core.Now(ctx))
	if err != nil {
		return nil, err
	}
	fresh, err := users.Find(ctx, p.ID)
	if err != nil {
		return nil, err
	}
	if fresh == nil || !equal(p.EmailHash, hashToken(normalizeVerificationEmail((*fresh).EmailForVerification()))) || !(*fresh).EmailVerified() {
		return nil, invalidField("token", verifyInvalid)
	}
	if updated || g != nil {
		verified := *fresh
		if err := db.AfterCommit(ctx, func(ctx context.Context) error {
			if g != nil {
				g.refresh(&verified)
			}
			if updated {
				dispatch(context.WithoutCancel(ctx), EmailVerified[U]{User: verified})
			}
			return nil
		}); err != nil {
			return nil, err
		}
	}
	return fresh, nil
}

func sealVerification(ctx context.Context, st *state, id, email string) (string, error) {
	plain, err := json.Marshal(emailVerification{
		ID:        id,
		EmailHash: hashToken(normalizeVerificationEmail(email)),
		Expires:   core.Now(ctx).Add(st.cfg.EmailVerification.TTL).UnixMicro(),
	})
	if err != nil {
		return "", err
	}
	sealed, err := hash.Encrypt(ctx, append([]byte(verifySealedAs), plain...))
	if err != nil {
		return "", fmt.Errorf("auth: email verification tokens are encrypted: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(sealed), nil
}

func openVerification(ctx context.Context, token string) (emailVerification, bool, error) {
	var p emailVerification
	if token == "" {
		return p, false, nil
	}
	sealed, err := base64.RawURLEncoding.DecodeString(token)
	if err != nil {
		return p, false, nil //nolint:nilerr // malformed token is invalid input, not an internal error
	}
	plain, err := hash.Decrypt(ctx, sealed)
	if errors.Is(err, hash.ErrDecrypt) {
		return p, false, nil
	}
	if err != nil {
		return p, false, fmt.Errorf("auth: email verification tokens are encrypted: %w", err)
	}
	value, ok := bytes.CutPrefix(plain, []byte(verifySealedAs))
	if !ok || json.Unmarshal(value, &p) != nil {
		return p, false, nil //nolint:nilerr // malformed payload is invalid input
	}
	if p.ID == "" || p.EmailHash == "" || p.Expires <= core.Now(ctx).UnixMicro() {
		return p, false, nil
	}
	return p, true, nil
}
