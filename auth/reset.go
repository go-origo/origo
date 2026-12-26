package auth

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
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
	// resetThrottle is the name of the limit of reset requests in the cache.
	resetThrottle = "password_reset"

	resetThrottled = "Too many password reset attempts. Please try again in %d seconds."
	resetInvalid   = "This password reset token is invalid."
)

// PasswordResetConfig configures SendPasswordReset and ResetPassword.
type PasswordResetConfig struct {
	// TTL is how long a token works: 60 minutes by default, and at least a second.
	TTL time.Duration
	// Throttle is how long a login waits between two requests for a token: 60 seconds by
	// default, and at least a second.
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

// SendPasswordReset makes a password reset token for the user with this login and gives
// it to deliver, which sends it, such as in the link of a mail. The token replaces the
// user's previous one. Only its hash is stored.
//
//	err := auth.SendPasswordReset(ctx, in.Email, func(ctx context.Context, user *models.User, token string) error {
//		return mail.To(user).Queued(ctx, mails.ResetPassword{Email: user.Email, Token: token})
//	})
//
// Send it to the address of user, never to the one of the request: a database may take
// two spellings for the same login.
//
// It returns nil without calling deliver when no account has the login, so answer the
// same in both cases. Queue the message: a slow deliver, or its error, still tells the
// accounts apart. When deliver fails, the token is deleted and its error returned, and the
// user may ask again at once.
//
// A login waits PasswordResetConfig.Throttle between requests, whether it has an account
// or not; a request that comes too early gets a validation error on Config.Username. It
// needs no session.
func SendPasswordReset[U Authenticatable](ctx context.Context, login string, deliver func(ctx context.Context, user *U, token string) error) error {
	if deliver == nil {
		return errors.New("auth: SendPasswordReset needs a function that delivers the token, not nil")
	}
	st, err := module.From(ctx)
	if err != nil {
		return err
	}
	users, err := usersOf[U](ctx)
	if err != nil {
		return err
	}
	key := foldLogin(login)
	if st.cfg.PasswordReset.DisableThrottle {
		return sendPasswordReset(ctx, st, users, login, key, deliver)
	}
	// First, so that it says nothing about the account.
	err = cache.Hit(ctx, resetThrottle, key, cache.Limit{Max: 1, Per: st.cfg.PasswordReset.Throttle})
	if e, ok := errors.AsType[cache.TooManyAttempts](err); ok {
		seconds := max(e.RetryAfter, 1)
		dispatch(ctx, PasswordResetThrottled{Login: login, IP: clientIP(ctx), RetryAfter: time.Duration(seconds) * time.Second})
		return st.invalid(fmt.Sprintf(resetThrottled, seconds))
	}
	if err != nil {
		return err
	}
	if err := sendPasswordReset(ctx, st, users, login, key, deliver); err != nil {
		clean, cancel := context.WithTimeout(context.WithoutCancel(ctx), checkTimeout)
		defer cancel()
		if cerr := cache.Clear(clean, resetThrottle, key); cerr != nil {
			slog.ErrorContext(ctx, "auth: clear the limit of password resets", "error", cerr)
		}
		return err
	}
	return nil
}

func sendPasswordReset[U Authenticatable](ctx context.Context, st *state, users Users[U], login, key string, deliver func(context.Context, *U, string) error) error {
	user, err := users.FindForLogin(ctx, login)
	if err != nil || user == nil {
		return err
	}
	raw := make([]byte, 32)
	_, _ = rand.Read(raw)
	token := base64.RawURLEncoding.EncodeToString(raw)
	tokens, now := st.cfg.PasswordReset.Tokens, core.Now(ctx)
	rec := ResetTokenRecord{
		Key: key, UserID: (*user).AuthIdentifier(), TokenHash: hashToken(token),
		CreatedAt: now, ExpiresAt: now.Add(st.cfg.PasswordReset.TTL),
	}
	if err := tokens.Put(ctx, rec); err != nil {
		return err
	}
	if err := deliver(ctx, user, token); err != nil {
		clean, cancel := context.WithTimeout(context.WithoutCancel(ctx), checkTimeout)
		defer cancel()
		if _, derr := tokens.Consume(clean, rec.Key, rec.UserID, rec.TokenHash, rec.CreatedAt.Add(-time.Second)); derr != nil {
			slog.ErrorContext(ctx, "auth: delete a password reset token that was not delivered", "error", derr)
		}
		return err
	}
	dispatch(ctx, PasswordResetRequested[U]{User: *user})
	return nil
}

func clientIP(ctx context.Context) string {
	if addr := core.ClientAddr(ctx); addr.IsValid() {
		return addr.String()
	}
	return ""
}

// ResetPassword stores a new password for the user with this login, if token is the one
// SendPasswordReset made for them, and returns the user. The token works once. For a wrong
// or expired token, and an unknown login, it returns a validation error on
// Config.Username: "This password reset token is invalid."
//
// Every session and remember cookie of the user stops working, and their WebSocket
// connections close. Nobody is logged in: call Login with the returned user for that. It
// needs no session. In a database transaction of the caller the sessions end, and
// PasswordReset is dispatched, once it commits.
func ResetPassword[U Authenticatable](ctx context.Context, login, token, password string) (*U, error) {
	st, err := module.From(ctx)
	if err != nil {
		return nil, err
	}
	users, err := usersOf[U](ctx)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(login) == "" || token == "" {
		return nil, st.invalid(resetInvalid)
	}
	tokens, key, tokenHash := st.cfg.PasswordReset.Tokens, foldLogin(login), hashToken(token)
	// Checked before the password is hashed, which is slow on purpose: a made-up token must
	// not cost that. Consume decides.
	rec, err := tokens.Find(ctx, key)
	if err != nil {
		return nil, err
	}
	if !rec.opens(tokenHash, core.Now(ctx)) {
		return nil, st.invalid(resetInvalid)
	}
	user, err := users.FindForLogin(ctx, login)
	if err != nil {
		return nil, err
	}
	if user == nil || (*user).AuthIdentifier() != rec.UserID {
		return nil, st.invalid(resetInvalid)
	}
	hashed, err := hash.Make(ctx, password)
	if err != nil {
		return nil, err
	}

	var fresh *U
	reset := func(ctx context.Context) error {
		id := (*user).AuthIdentifier()
		if ok, err := tokens.Consume(ctx, key, id, tokenHash, core.Now(ctx)); err != nil {
			return err
		} else if !ok {
			return st.invalid(resetInvalid)
		}
		if ok, err := users.UpdatePassword(ctx, user, hashed); err != nil {
			return err
		} else if !ok { // another request changed the password meanwhile
			return st.invalid(resetInvalid)
		}
		if err := users.UpdateRememberToken(ctx, user, newToken()); err != nil {
			return err
		}
		var err error
		if fresh, err = users.Find(ctx, id); err != nil {
			return err
		}
		if fresh == nil || !stores(ctx, *fresh, hashed, password) {
			return st.invalid(resetInvalid)
		}
		changed := *fresh
		// After the outermost commit: a rollback must not end the sessions, and a session
		// store in the same SQLite database can't write before it.
		return db.AfterCommit(ctx, func(ctx context.Context) error {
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
