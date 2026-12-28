package auth

import (
	"context"
	"errors"
	"time"

	"github.com/go-origo/origo/auth/internal/testhook"
	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/channel"
	"github.com/go-origo/origo/session"
)

const (
	// confirmationKey is the session key of the confirmation.
	confirmationKey = "_auth.web.password_confirmed"
	// confirmedFor is how long a confirmation lasts by default.
	confirmedFor = 3 * time.Hour
)

// PasswordConfirmationRequired is returned when the logged-in user has to confirm their
// password with ConfirmPassword first. HTTP answers it with 423 Locked, and the other
// channels as a forbidden error.
type PasswordConfirmationRequired struct {
	core.Forbidden[PasswordConfirmationRequired] `message:"Password confirmation required." http:"status=423"`
}

// passwordKey marks a command behind RequirePassword, which no token passes.
type passwordKey struct{}

// confirmation is what the session holds. It ends with the login that made it, so a new
// password ends it too; the user is in it for a call that WithUser makes someone else's.
type confirmation struct {
	User string    `json:"user"`
	At   time.Time `json:"at"`
}

// RequirePassword is WithAuth that also asks for the password again: it lets only users
// through who called ConfirmPassword within the last three hours, or within the duration
// it is given. Others get PasswordConfirmationRequired:
//
//	a.WithAuth().HTTP("POST /confirm-password").Command(accounts.Confirm)
//	a.RequirePassword().HTTP("DELETE /account").Command(accounts.Delete)
//	a.RequirePassword(15 * time.Minute).HTTP("POST /payouts").Command(payouts.Create)
//
// Zero or a negative duration means three hours, as in Laravel for Go, so check one that
// comes from a setting: an empty setting would keep the action open for longer than meant.
//
// The confirmation is in the session, so a caller without one, such as one with a personal
// access token or a user that Config.Guard or WithUser sets, never passes. A user without a
// password can't confirm it either. A WebSocket connection has the confirmation of its
// handshake: connect again after confirming.
func (a *Auth[S, U]) RequirePassword(within ...time.Duration) *S {
	limit := confirmedWithin("RequirePassword", within)
	return a.Chain(func(chain *core.App) {
		chain.Set(passwordKey{}, true)
		chain.With(func(ctx context.Context, _ signedIn[U], next core.Next) core.Err[PasswordConfirmationRequired] {
			if !currentOf(ctx).passwordConfirmed(ctx, limit) {
				return PasswordConfirmationRequired{}
			}
			err := next(ctx)
			return err
		})
	})
}

// confirmedWithin is the optional duration of RequirePassword and PasswordConfirmed.
func confirmedWithin(name string, within []time.Duration) time.Duration {
	if len(within) > 1 {
		panic("auth: " + name + " takes at most one duration")
	}
	if len(within) == 1 && within[0] > 0 {
		return within[0]
	}
	return confirmedFor
}

// ConfirmPassword checks that password is the logged-in user's and remembers it in the
// session, for RequirePassword and PasswordConfirmed. A login, a logout and a new password,
// also that of LogoutOtherDevices, end the confirmation; a login does not count as one.
//
// The session keeps its ID, as in Laravel for Go, so a copy of its cookie is confirmed too.
// Call session.Regenerate first to end the copies, and the requests still using the old
// cookie with them.
//
// For a wrong password it returns a validation error on "password": "The provided password
// is incorrect." It counts within the limit of CurrentPassword, and returns the same error
// over it. It returns Unauthenticated for a guest, and an error where Attempt does.
func ConfirmPassword(ctx context.Context, password string) error {
	g, err := sessionOf(ctx, "ConfirmPassword")
	if err != nil {
		return err
	}
	return g.confirmPassword(ctx, password)
}

// PasswordConfirmed is RequirePassword for a check inside a command that is only sometimes
// sensitive. It returns nil when the logged-in user confirmed their password within the last
// three hours, or within the duration it is given, read as RequirePassword reads it. Otherwise
// it returns PasswordConfirmationRequired, also for a guest; the command declares that error:
//
//	if in.Amount > 1000 {
//		if err := auth.PasswordConfirmed(ctx, 15*time.Minute); err != nil {
//			return Payout{}, err
//		}
//	}
//
// It panics where User does, and when it is given two durations.
func PasswordConfirmed(ctx context.Context, within ...time.Duration) error {
	if currentOf(ctx).passwordConfirmed(ctx, confirmedWithin("PasswordConfirmed", within)) {
		return nil
	}
	return PasswordConfirmationRequired{}
}

// MarkPasswordConfirmed is ConfirmPassword without a password, for a package of origo that
// checked in another way that the logged-in user is there, such as origo/auth/passkeys.
func MarkPasswordConfirmed(_ channel.Key, ctx context.Context) error {
	g, err := sessionOf(ctx, "MarkPasswordConfirmed")
	if err != nil {
		return err
	}
	return g.markPasswordConfirmed(ctx)
}

func (g *guard[U]) confirmPassword(ctx context.Context, password string) error {
	user := g.currentUser()
	if user == nil {
		return Unauthenticated{}
	}
	valid, err := g.verifyPassword(ctx, "password", password)
	if err != nil {
		return err
	}
	if !valid {
		return invalid("password", wrongPassword)
	}
	return g.markPasswordConfirmed(ctx)
}

func (g *guard[U]) markPasswordConfirmed(ctx context.Context) error {
	id := g.userID()
	if id == "" {
		return Unauthenticated{}
	}
	session.Put(ctx, confirmationKey, confirmation{User: id, At: core.Now(ctx).UTC()})
	return nil
}

func (g *guard[U]) passwordConfirmed(ctx context.Context, within time.Duration) bool {
	id := g.userID()
	if id == "" {
		return false
	}
	if confirmed, ok := ctx.Value(testhook.PasswordConfirmed{}).(string); ok && confirmed == id {
		return true
	}
	// The session of ctx may be another user's: a request guard or WithUser set this one.
	if errors.Is(g.noSession, session.ErrNoSession) {
		return false
	}
	c, ok := session.Value[confirmation](ctx, confirmationKey)
	age := core.Now(ctx).Sub(c.At)
	return ok && c.User == id && age >= 0 && age < within
}
