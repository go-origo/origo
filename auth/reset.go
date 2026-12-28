package auth

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"log/slog"
	"strings"
	"time"

	"github.com/go-origo/origo/cache"
	"github.com/go-origo/origo/core"
	db "github.com/go-origo/origo/database"
	"github.com/go-origo/origo/hash"
	"github.com/go-origo/origo/session"
)

const (
	// resetWait and the ID of a user are the cache key of their wait for another token.
	resetWait = "auth:password_reset:"

	resetInvalid = "This password reset token is invalid."
)

// PasswordResetConfig configures SendResetLinkWith and ResetPassword.
type PasswordResetConfig struct {
	// TTL is how long a token works: 60 minutes by default, and at least a second.
	TTL time.Duration
	// Throttle is how long after a token a user gets no other, unless they reset the
	// password: 60 seconds by default, and at least a second.
	Throttle time.Duration
	// DisableThrottle turns that wait off.
	DisableThrottle bool
	// Table is the database table of the tokens: password_reset_tokens by default. A
	// migration creates it with CreatePasswordResetTokensTable.
	Table string
	// Tokens keeps the tokens: DatabaseResetTokens(Table) by default.
	Tokens ResetTokens
}

func (c PasswordResetConfig) validate() error {
	var errs []error
	if c.TTL < 0 {
		errs = append(errs, errors.New("PasswordReset.TTL must not be negative"))
	}
	if c.Throttle < 0 {
		errs = append(errs, errors.New("PasswordReset.Throttle must not be negative: set DisableThrottle to turn it off"))
	}
	if c.Table != "" {
		errs = append(errs, validateTable(c.Table))
	}
	if t, ok := c.Tokens.(databaseTokens); ok {
		errs = append(errs, validateTable(string(t)))
	}
	return errors.Join(errs...)
}

func (c PasswordResetConfig) withDefaults() PasswordResetConfig {
	if c.TTL <= 0 {
		c.TTL = time.Hour
	}
	if c.Throttle <= 0 {
		c.Throttle = time.Minute
	}
	c.TTL, c.Throttle = max(c.TTL, time.Second), max(c.Throttle, time.Second)
	if c.Table == "" {
		c.Table = defaultResetTable
	}
	if c.Tokens == nil {
		c.Tokens = DatabaseResetTokens(c.Table)
	}
	return c
}

// SendResetLinkWith makes a password reset token for the user with this email address and
// gives it to deliver, which sends it, such as in the link of a mail. The token replaces
// the user's previous one. Only its hash is stored.
//
//	err := auth.SendResetLinkWith(ctx, in.Email, func(ctx context.Context, user *models.User, token string) error {
//		msg, err := mail.To(user).Queued(ctx, mails.ResetPassword{Email: user.Email, Token: token})
//		if err != nil {
//			return err
//		}
//		return jobs.SendMail.Dispatch(ctx, msg)
//	})
//
// Send it to the address of user, never to the one of the request: a database may take
// two spellings for the same address.
//
// It returns nil without calling deliver when no account has the address, and when the
// user got a token less than PasswordResetConfig.Throttle ago, so answer the same in every
// case. Queue the message: a slow deliver, or its error, still tells the accounts apart.
// When deliver fails, the token is deleted and its error returned, and the user may ask
// again at once.
//
// The wait is of the user, so requests for other addresses can't use it up. To limit a
// client that tries many addresses, put cache.Throttle on the command. It needs no session.
func SendResetLinkWith[U Authenticatable](ctx context.Context, email string, deliver func(ctx context.Context, user *U, token string) error) error {
	if deliver == nil {
		return errors.New("auth: SendResetLinkWith needs a function that delivers the token, not nil")
	}
	st, err := module.From(ctx)
	if err != nil {
		return err
	}
	users, err := usersOf[U](ctx)
	if err != nil {
		return err
	}
	user, err := users.FindByEmail(ctx, email)
	if err != nil || user == nil {
		return err
	}
	if st.cfg.PasswordReset.DisableThrottle {
		return sendResetLink(ctx, st, user, email, deliver)
	}
	id, wait := (*user).AuthIdentifier(), st.cfg.PasswordReset.Throttle
	// Not cache.Hit: its X-RateLimit headers would say that the account exists.
	first, err := cache.Add(ctx, resetWait+id, core.Now(ctx).Add(wait), wait)
	if err != nil {
		return err
	}
	if !first {
		// Only for the event: without the time, it says a second.
		until, _, _ := cache.Get[time.Time](ctx, resetWait+id)
		left := until.Sub(core.Now(ctx)).Round(time.Second)
		dispatch(ctx, PasswordResetThrottled{Login: email, IP: clientIP(ctx), RetryAfter: max(left, time.Second)})
		return nil // an error would say that the account exists
	}
	if err := sendResetLink(ctx, st, user, email, deliver); err != nil {
		endResetWait(ctx, id)
		return err
	}
	return nil
}

// endResetWait lets the user ask for another token at once.
func endResetWait(ctx context.Context, id string) {
	clean, cancel := context.WithTimeout(context.WithoutCancel(ctx), checkTimeout)
	defer cancel()
	if err := cache.Forget(clean, resetWait+id); err != nil {
		slog.ErrorContext(ctx, "auth: end the wait for another password reset", "error", err)
	}
}

func sendResetLink[U Authenticatable](ctx context.Context, st *state, user *U, email string, deliver func(context.Context, *U, string) error) error {
	raw := make([]byte, 32)
	_, _ = rand.Read(raw)
	token := base64.RawURLEncoding.EncodeToString(raw)
	tokens, now := st.cfg.PasswordReset.Tokens, core.Now(ctx)
	rec := ResetTokenRecord{
		UserID: (*user).AuthIdentifier(), Email: email, TokenHash: hashToken(token),
		CreatedAt: now, ExpiresAt: now.Add(st.cfg.PasswordReset.TTL),
	}
	if err := tokens.Put(ctx, rec); err != nil {
		return err
	}
	if err := deliver(ctx, user, token); err != nil {
		clean, cancel := context.WithTimeout(context.WithoutCancel(ctx), checkTimeout)
		defer cancel()
		if _, derr := tokens.Consume(clean, rec.UserID, rec.TokenHash, rec.CreatedAt.Add(-time.Second)); derr != nil {
			slog.ErrorContext(ctx, "auth: delete a password reset token that was not delivered", "error", derr)
		}
		return err
	}
	dispatch(ctx, PasswordResetLinkSent[U]{User: *user})
	return nil
}

func clientIP(ctx context.Context) string {
	if addr := core.ClientAddr(ctx); addr.IsValid() {
		return addr.String()
	}
	return ""
}

// ValidateResetToken reports whether ResetPassword would take token for the user with this
// email address, so that a page can say that the link expired before the user types a
// password. It returns nil, or the validation error of ResetPassword. The token still works
// afterwards.
//
//	err := auth.ValidateResetToken[models.User](ctx, in.Email, in.Token)
func ValidateResetToken[U Authenticatable](ctx context.Context, email, token string) error {
	st, err := module.From(ctx)
	if err != nil {
		return err
	}
	users, err := usersOf[U](ctx)
	if err != nil {
		return err
	}
	_, err = resetUser(ctx, st, users, email, token)
	return err
}

// resetUser returns the user with this email address if token is theirs, and otherwise a
// validation error.
func resetUser[U Authenticatable](ctx context.Context, st *state, users Users[U], email, token string) (*U, error) {
	if strings.TrimSpace(email) == "" || token == "" {
		return nil, invalidField("email", resetInvalid)
	}
	user, err := users.FindByEmail(ctx, email)
	if err != nil {
		return nil, err
	}
	if user == nil {
		return nil, invalidField("email", resetInvalid)
	}
	id := (*user).AuthIdentifier()
	rec, err := st.cfg.PasswordReset.Tokens.Find(ctx, id)
	if err != nil {
		return nil, err
	}
	if !rec.opens(hashToken(token), core.Now(ctx)) {
		return nil, invalidField("email", resetInvalid)
	}
	if rec.Email != email {
		// Another spelling, or an address the user left: whoever reads the old mailbox must
		// not reset the password. Only the database knows which spellings are the same.
		owner, err := users.FindByEmail(ctx, rec.Email)
		if err != nil {
			return nil, err
		}
		if owner == nil || (*owner).AuthIdentifier() != id {
			return nil, invalidField("email", resetInvalid)
		}
	}
	return user, nil
}

// ResetPassword stores a new password for the user with this email address, if token is the
// one SendResetLinkWith made for them, and returns the user. The token works once, and no
// longer once the address it was asked for is not the user's. For a wrong or expired token,
// and an unknown address, it returns a validation error on "email": "This password reset
// token is invalid."
//
// Every session and remember cookie of the user stops working, and their WebSocket
// connections close. Nobody is logged in: call Login with the returned user for that. The
// user may ask for another token at once. It needs no session. In a database transaction of
// the caller the sessions and the wait end, and PasswordReset is dispatched, once it
// commits.
func ResetPassword[U Authenticatable](ctx context.Context, email, token, password string) (*U, error) {
	st, err := module.From(ctx)
	if err != nil {
		return nil, err
	}
	users, err := usersOf[U](ctx)
	if err != nil {
		return nil, err
	}
	// Before the password is hashed, which is slow on purpose: a made-up token must not cost
	// that. Consume decides.
	user, err := resetUser(ctx, st, users, email, token)
	if err != nil {
		return nil, err
	}
	id, tokens, tokenHash := (*user).AuthIdentifier(), st.cfg.PasswordReset.Tokens, hashToken(token)
	hashed, err := hash.Make(ctx, password)
	if err != nil {
		return nil, err
	}

	var fresh *U
	reset := func(ctx context.Context) error {
		if ok, err := tokens.Consume(ctx, id, tokenHash, core.Now(ctx)); err != nil {
			return err
		} else if !ok {
			return invalidField("email", resetInvalid)
		}
		if ok, err := users.UpdatePassword(ctx, user, hashed); err != nil {
			return err
		} else if !ok { // another request changed the password meanwhile
			return invalidField("email", resetInvalid)
		}
		if err := users.UpdateRememberToken(ctx, user, newToken()); err != nil {
			return err
		}
		var err error
		if fresh, err = users.Find(ctx, id); err != nil {
			return err
		}
		if fresh == nil || !stores(ctx, *fresh, hashed, password) {
			return invalidField("email", resetInvalid)
		}
		changed := *fresh
		// After the outermost commit: a rollback must not end the sessions, and a session
		// store in the same SQLite database can't write before it.
		return db.AfterCommit(ctx, func(ctx context.Context) error {
			if !st.cfg.PasswordReset.DisableThrottle {
				endResetWait(ctx, id)
			}
			passwordReset(context.WithoutCancel(ctx), changed)
			return nil
		})
	}
	if s, ok := tokens.(transactional); ok {
		err = s.transact(ctx, reset)
	} else {
		err = reset(ctx)
	}
	if err != nil {
		return nil, err
	}
	return fresh, nil
}

// passwordReset ends the sessions of user. The password is already changed, so a failure
// is only logged: the fingerprint keeps the sessions that stay from logging anybody in.
func passwordReset[U Authenticatable](ctx context.Context, user U) {
	if err := session.DestroyUserSessions(ctx, user.AuthIdentifier()); err != nil {
		slog.ErrorContext(ctx, "auth: end the sessions of a user who reset the password", "user", user.AuthIdentifier(), "error", err)
	}
	dispatch(ctx, PasswordReset[U]{User: user})
}

// PrunePasswordResetTokens deletes the expired tokens and returns how many there were. Run
// it now and then, such as from a daily cron job: they only take space.
func PrunePasswordResetTokens(ctx context.Context) (int64, error) {
	st, err := module.From(ctx)
	if err != nil {
		return 0, err
	}
	return st.cfg.PasswordReset.Tokens.Prune(ctx, core.Now(ctx))
}
