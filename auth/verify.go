package auth

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"time"

	"github.com/go-origo/origo/core"
	db "github.com/go-origo/origo/database"
	"github.com/go-origo/origo/hash"
)

const (
	// verifySealedAs starts what an email verification token encrypts, so that another
	// value encrypted with HASH_KEY, such as a remember cookie, is not taken for one.
	verifySealedAs = "verify_email|"
	verifyInvalid  = "This email verification token is invalid."
)

// EmailVerificationConfig configures SendVerificationLinkWith and VerifyEmail.
type EmailVerificationConfig struct {
	// TTL is how long a token works: 60 minutes by default, and at least a second.
	TTL time.Duration
}

func (c EmailVerificationConfig) validate() error {
	if c.TTL < 0 {
		return errors.New("EmailVerification.TTL must not be negative")
	}
	return nil
}

func (c EmailVerificationConfig) withDefaults() EmailVerificationConfig {
	if c.TTL <= 0 {
		c.TTL = time.Hour
	}
	c.TTL = max(c.TTL, time.Second)
	return c
}

// emailVerification is the encrypted payload of an email verification token.
type emailVerification struct {
	ID        string `json:"id"`
	EmailHash string `json:"email_hash"`
	Expires   int64  `json:"expires"` // UnixMicro
}

// SendVerificationLinkWith makes a time-limited, encrypted verification token for user and
// gives it to deliver, which sends it, such as in the link of a mail. It needs HASH_KEY
// (and accepts HASH_PREVIOUS_KEYS on rotation).
//
//	err := auth.SendVerificationLinkWith(ctx, &in.User, func(ctx context.Context, user *models.User, token string) error {
//		msg, err := mail.To(user).Queued(ctx, mails.VerifyEmail{Token: token})
//		if err != nil {
//			return err
//		}
//		return jobs.SendMail.Dispatch(ctx, msg)
//	})
//
// For a user whose email is already verified, it returns nil without calling deliver. So
// when the email changes, the app must clear email_verified_at in the same update: the
// new address counts as verified otherwise.
//
// It has no limit of its own, so that a user who corrects a wrong address gets the link at
// once. Put one on the command that sends the link again:
//
//	a.With(cache.Throttle("resend-verification",
//		func(_ context.Context, in caller) string { return in.User.AuthIdentifier() },
//		cache.Limit{Max: 6, Per: time.Minute}))
func SendVerificationLinkWith[U MustVerifyEmail](ctx context.Context, user *U, deliver func(ctx context.Context, user *U, token string) error) error {
	if user == nil {
		return errors.New("auth: SendVerificationLinkWith needs a user, not nil")
	}
	if deliver == nil {
		return errors.New("auth: SendVerificationLinkWith needs a function that delivers the token, not nil")
	}
	st, err := module.From(ctx)
	if err != nil {
		return err
	}
	if _, err := usersOf[U](ctx); err != nil {
		return err
	}
	if (*user).HasVerifiedEmail() {
		return nil
	}
	id := (*user).AuthIdentifier()
	if id == "" {
		return errors.New("auth: SendVerificationLinkWith needs a user with an identifier")
	}
	email := (*user).EmailForVerification()
	if strings.TrimSpace(email) == "" {
		return errors.New("auth: SendVerificationLinkWith needs a user with an email address")
	}
	token, err := sealVerification(ctx, st, id, email)
	if err != nil {
		return err
	}
	if err := deliver(ctx, user, token); err != nil {
		return err
	}
	dispatch(ctx, EmailVerificationSent[U]{User: *user})
	return nil
}

// VerifyEmail verifies the email address of the user token was made for and returns the
// user. For a wrong, expired, or mismatched token, it returns a validation error on
// "token": "This email verification token is invalid."
//
// The token binds the user ID and the email address exactly as stored: addresses that
// differ only in case or accents can be different mailboxes. Changing the email
// invalidates older links. If a user is logged in on ctx, token must belong to them;
// otherwise VerifyEmail looks up the user from token. Calling VerifyEmail for a user who is
// already verified returns the user without dispatching EmailVerified again.
//
// Put the command behind WithAuth, so that only the user who is logged in can verify their
// own address:
//
//	a.WithAuth().HTTP("POST /email/verify").Command(account.VerifyEmail)
//
// It also works on a Public route, for a link opened on another device, but there anyone can
// register with the address of somebody else, whose click on the link then verifies it.
//
// In a database transaction of the caller, EmailVerified is dispatched once it commits.
func VerifyEmail[U MustVerifyEmail](ctx context.Context, token string) (*U, error) {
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
	if user == nil || !equal(p.EmailHash, hashToken((*user).EmailForVerification())) {
		return nil, invalidField("token", verifyInvalid)
	}
	g, _ := find(ctx).(*guard[U])
	if (*user).HasVerifiedEmail() {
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
	updated, err := verifier.MarkEmailAsVerified(ctx, user, core.Now(ctx))
	if err != nil {
		return nil, err
	}
	fresh, err := users.Find(ctx, p.ID)
	if err != nil {
		return nil, err
	}
	if fresh == nil || !equal(p.EmailHash, hashToken((*fresh).EmailForVerification())) || !(*fresh).HasVerifiedEmail() {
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
		EmailHash: hashToken(email),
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
