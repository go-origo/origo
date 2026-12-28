package auth

import (
	"context"
	"crypto/rand"
	"fmt"
	"reflect"
	"strings"
	"time"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/cache"
	"github.com/go-origo/origo/core"
	db "github.com/go-origo/origo/database"
	"github.com/go-origo/origo/database/model"
	"github.com/go-origo/origo/hash"
	"github.com/go-origo/origo/internal/channel"
	"github.com/go-origo/origo/session"
)

const (
	// Session keys.
	setupKey     = "_auth.web.two_factor_setup"
	challengeKey = "_auth.web.two_factor_challenge"
	// challengeFor is how long a login waits for its code.
	challengeFor = 10 * time.Minute
	// twoFactorThrottle is the name of the limits of codes in the cache.
	twoFactorThrottle = "two_factor"

	invalidCode      = "The provided two-factor authentication code was invalid."
	expiredChallenge = "Your login has expired. Please log in again."
	settingsChanged  = "Your two-factor settings changed. Please try again."
)

// ErrTwoFactorRequired is what Attempt, AttemptThrottled and LoginWithTwoFactor return when
// the user still has to enter a code: see CompleteTwoFactorChallenge. It is no failure, so a
// command that returns it answers HTTP with status 200 and {"two_factor":true}, as Laravel for
// Go does, in place of its output. Neither the OpenAPI document nor the TypeScript client of
// origo client:ts knows this answer, so a client of theirs takes it for the output. With one
// of them, return the same answer in an output of your own:
//
//	type LoginOutput struct {
//		User      *models.User `json:"user,omitzero"`
//		TwoFactor bool         `json:"two_factor,omitzero"`
//	}
//
//	err := auth.Attempt(ctx, in.Email, in.Password, in.Remember)
//	if errors.Is(err, auth.ErrTwoFactorRequired) {
//		return LoginOutput{TwoFactor: true}, nil
//	}
//
// It is an error for db.Transaction, though, which rolls back: do not call Attempt inside one.
// The rollback would undo a password hash that Attempt renewed for new hash settings, and the
// login could then never finish.
var ErrTwoFactorRequired error = core.AnswerError(channel.Key{}, core.CategoryUnauthenticated,
	"two_factor_required", "Two-factor authentication is required.", `{"two_factor":true}`)

// TwoFactorAuthenticatable is what the user model implements, on value receivers, for
// two-factor authentication. The app then needs HASH_KEY, and does not start without it.
// env:check and deploy:check do not report that, so set the key in every environment before
// you deploy the model.
//
//	TwoFactor *auth.TwoFactorCredentials `json:"-"` // t.Text("two_factor").Nullable()
//
//	func (u User) TwoFactorCredentials() *auth.TwoFactorCredentials { return u.TwoFactor }
//	func (u User) TwoFactorAccount() string                         { return u.Email }
type TwoFactorAuthenticatable interface {
	Authenticatable
	// TwoFactorCredentials returns the two_factor column: nil when it is NULL, which is
	// until the user confirms the setup.
	TwoFactorCredentials() *TwoFactorCredentials
	// TwoFactorAccount returns the name of the account in the authenticator app, such as the
	// email.
	TwoFactorAccount() string
}

// TwoFactorUpdater is what a Users also implements if its user model is
// TwoFactorAuthenticatable. ModelUsers does.
type TwoFactorUpdater[U any] interface {
	// UpdateTwoFactor stores update if the user still has the password hash and the
	// two-factor column of user, and returns the user it stored. Otherwise it changes nothing
	// and returns nil, nil: another request changed them meanwhile, or used the same code.
	// Compare and write in one step.
	UpdateTwoFactor(ctx context.Context, user *U, update TwoFactorUpdate) (*U, error)
}

// TwoFactorUpdate is what UpdateTwoFactor stores.
type TwoFactorUpdate struct {
	credentials   *TwoFactorCredentials
	rememberToken string
}

// Credentials returns the value for the two-factor column, or nil to disable two-factor
// authentication.
func (u TwoFactorUpdate) Credentials() *TwoFactorCredentials { return u.credentials }

// IsDisable reports whether the update removes the credentials.
func (u TwoFactorUpdate) IsDisable() bool { return u.credentials == nil }

// RememberToken returns the remember token to store as well when IsDisable, or "".
func (u TwoFactorUpdate) RememberToken() string { return u.rememberToken }

// HasTwoFactor reports whether user confirmed two-factor authentication. It is false for nil.
func HasTwoFactor[U TwoFactorAuthenticatable](user *U) bool {
	return user != nil && credentialsOf(*user) != nil
}

// LoginWithTwoFactor is Login, but asks a user with two-factor authentication for a code as
// Attempt does: after Validate, a password reset or a social login.
func LoginWithTwoFactor[U Authenticatable](ctx context.Context, user *U, remember bool) error {
	c, err := sessionOf(ctx, "LoginWithTwoFactor")
	if err != nil {
		return err
	}
	g, ok := c.(*guard[U])
	if !ok {
		return errOtherUser
	}
	return g.loginWithTwoFactor(ctx, user, remember)
}

// CompleteTwoFactorChallenge finishes the login that ErrTwoFactorRequired left waiting in the
// session, with a code of the user's authenticator app or one of their recovery codes. Its
// command is Public:
//
//	func Challenge(ctx context.Context, in ChallengeInput) (core.NoOutput, core.NoErrors) {
//		err := auth.CompleteTwoFactorChallenge(ctx, in.Code)
//		return core.NoOutput{}, err
//	}
//
// The login waits ten minutes, and ends when the user's password or authenticator changes. A
// missing or expired one is an error of core.CategoryUnauthenticated: "Your login has expired.
// Please log in again."
//
// A code works once, up to 30 seconds early or late. For a wrong one it returns a validation
// error on "code", with status 422 on HTTP. Each user has five attempts per minute, from all
// their logins together; over that it is an error of core.CategoryLimited on "code", with
// status 429 and Retry-After.
func CompleteTwoFactorChallenge(ctx context.Context, code string) error {
	g, err := sessionOf(ctx, "CompleteTwoFactorChallenge")
	if err != nil {
		return err
	}
	return g.completeTwoFactorChallenge(ctx, code)
}

// VerifyTwoFactor checks a code for user as CompleteTwoFactorChallenge does, with the same
// attempts and errors, but without a session or a login. It returns the user with the code
// marked as used.
//
// A command that hands out tokens for a password has to call it itself. Validate checks only
// the password, so without this step a token skips two-factor authentication:
//
//	user, err := auth.Validate[models.User](ctx, in.Email, in.Password)
//	if err != nil || user == nil { ... }
//	if auth.HasTwoFactor(user) {
//		if in.Code == "" {
//			return TokenOutput{TwoFactor: true}, nil // the app asks for the code and calls again
//		}
//		if _, err := auth.VerifyTwoFactor(ctx, user, in.Code); err != nil {
//			return TokenOutput{}, err
//		}
//	}
//	// Only now create the token.
func VerifyTwoFactor[U TwoFactorAuthenticatable](ctx context.Context, user *U, code string) (*U, error) {
	if user == nil {
		return nil, invalid("code", invalidCode)
	}
	users, err := usersOf[U](ctx)
	if err != nil {
		return nil, err
	}
	return useCode(ctx, users, user, code)
}

// EnableTwoFactor starts the setup of an authenticator app and keeps it in the session, until
// ConfirmTwoFactor. Calling it again keeps the same key. It does nothing for a user who
// already has two-factor authentication: to change the phone, disable it first.
//
// Put it, and the other functions that change two-factor authentication, behind
// RequirePassword:
//
//	secure := a.RequirePassword().Branch()
//	secure.HTTP("POST /two-factor").Command(accounts.EnableTwoFactor)
//	secure.HTTP("POST /two-factor/confirm").Command(accounts.ConfirmTwoFactor)
//	secure.HTTP("GET /two-factor/recovery-codes").Command(accounts.RecoveryCodes)
//	secure.HTTP("DELETE /two-factor").Command(accounts.DisableTwoFactor)
//	a.Public().HTTP("POST /two-factor/challenge").Command(accounts.Challenge)
//
// They return Unauthenticated for a guest, and an error where Attempt does.
func EnableTwoFactor(ctx context.Context) error {
	g, err := sessionOf(ctx, "EnableTwoFactor")
	if err != nil {
		return err
	}
	return g.enableTwoFactor(ctx)
}

// PendingTwoFactorSetup returns the setup that EnableTwoFactor started, for the user to scan,
// or nil if there is none.
func PendingTwoFactorSetup(ctx context.Context) (*TwoFactorSetup, error) {
	if _, err := sessionOf(ctx, "PendingTwoFactorSetup"); err != nil {
		return nil, err
	}
	setup, err := pendingSetupOf(ctx)
	if err != nil || setup == nil {
		return nil, err
	}
	app, err := origo.AppOf(ctx)
	if err != nil {
		return nil, err
	}
	return &TwoFactorSetup{secret: setup.Secret, account: setup.Account, issuer: app.Name}, nil
}

// ConfirmTwoFactor turns two-factor authentication on with the first code of the user's
// authenticator app, and gives them eight recovery codes: see RecoveryCodes. It ends the
// user's other sessions and remember cookies. The errors for a code are those of
// CompleteTwoFactorChallenge, also when no setup is pending; its attempts count apart.
func ConfirmTwoFactor(ctx context.Context, code string) error {
	g, err := sessionOf(ctx, "ConfirmTwoFactor")
	if err != nil {
		return err
	}
	return g.confirmTwoFactor(ctx, code)
}

// RecoveryCodes returns the recovery codes that the logged-in user has left, each of which
// replaces a code of the app once. It is nil without two-factor authentication, and an empty
// list when they used all. It returns Unauthenticated for a guest, and panics where User does.
func RecoveryCodes(ctx context.Context) ([]string, error) { return currentOf(ctx).recoveryCodes(ctx) }

// RegenerateRecoveryCodes replaces the recovery codes of the logged-in user with eight new
// ones. It does nothing without two-factor authentication.
func RegenerateRecoveryCodes(ctx context.Context) error {
	g, err := sessionOf(ctx, "RegenerateRecoveryCodes")
	if err != nil {
		return err
	}
	return g.regenerateRecoveryCodes(ctx)
}

// DisableTwoFactor turns two-factor authentication off, or cancels a pending setup. Turning
// it off ends the user's other sessions and remember cookies, and those from before it was
// on don't come back.
func DisableTwoFactor(ctx context.Context) error {
	g, err := sessionOf(ctx, "DisableTwoFactor")
	if err != nil {
		return err
	}
	return g.disableTwoFactor(ctx)
}

// The events of two-factor authentication. Name one with Event, as the others.
type (
	// TwoFactorChallenged is dispatched when a login waits for a code.
	TwoFactorChallenged[U any] struct {
		User U `json:"-"`
	}
	// TwoFactorFailed is dispatched when CompleteTwoFactorChallenge or VerifyTwoFactor refuse
	// a code.
	TwoFactorFailed[U any] struct {
		User U `json:"-"`
	}
	// TwoFactorThrottled is dispatched when the limit of codes refuses an attempt.
	TwoFactorThrottled[U any] struct {
		User       U             `json:"-"`
		RetryAfter time.Duration `json:"retry_after"`
	}
	// TwoFactorEnabled is dispatched by ConfirmTwoFactor.
	TwoFactorEnabled[U any] struct {
		User U `json:"-"`
	}
	// TwoFactorDisabled is dispatched by DisableTwoFactor, but not for a pending setup.
	TwoFactorDisabled[U any] struct {
		User U `json:"-"`
	}
	// RecoveryCodesGenerated is dispatched by ConfirmTwoFactor and RegenerateRecoveryCodes.
	RecoveryCodesGenerated[U any] struct {
		User U `json:"-"`
	}
	// RecoveryCodeUsed is dispatched when CompleteTwoFactorChallenge or VerifyTwoFactor
	// accept a recovery code. Remaining is how many the user has left.
	RecoveryCodeUsed[U any] struct {
		User      U   `json:"-"`
		Remaining int `json:"remaining"`
	}
)

func (TwoFactorChallenged[U]) eventName() string    { return "auth.two_factor_challenged" }
func (TwoFactorFailed[U]) eventName() string        { return "auth.two_factor_failed" }
func (TwoFactorThrottled[U]) eventName() string     { return "auth.two_factor_throttled" }
func (TwoFactorEnabled[U]) eventName() string       { return "auth.two_factor_enabled" }
func (TwoFactorDisabled[U]) eventName() string      { return "auth.two_factor_disabled" }
func (RecoveryCodesGenerated[U]) eventName() string { return "auth.recovery_codes_generated" }
func (RecoveryCodeUsed[U]) eventName() string       { return "auth.recovery_code_used" }

// twoFactor is the part of current that this file implements.
type twoFactor interface {
	completeTwoFactorChallenge(ctx context.Context, code string) error
	enableTwoFactor(ctx context.Context) error
	confirmTwoFactor(ctx context.Context, code string) error
	recoveryCodes(ctx context.Context) ([]string, error)
	regenerateRecoveryCodes(ctx context.Context) error
	disableTwoFactor(ctx context.Context) error
}

// checkTwoFactor fails the start of an app whose user model has two-factor authentication
// but whose configuration can't store it.
func checkTwoFactor[U Authenticatable](app *core.App, users Users[U]) error {
	var user U
	if _, ok := any(user).(TwoFactorAuthenticatable); !ok {
		if _, ok := any(&user).(TwoFactorAuthenticatable); ok {
			return fmt.Errorf("auth: %T has two-factor methods on pointer receivers, where a login does not see them: use value receivers", user)
		}
		return nil
	}
	if _, err := updaterOf(users); err != nil {
		return err
	}
	if _, err := hash.Encrypt(app.AppContext(channel.Key{}, context.Background()), nil); err != nil {
		return fmt.Errorf("auth: the two-factor credentials of %T are encrypted: %w", user, err)
	}
	return nil
}

func updaterOf[U Authenticatable](users Users[U]) (TwoFactorUpdater[U], error) {
	updater, ok := users.(TwoFactorUpdater[U])
	if !ok {
		return nil, fmt.Errorf("auth: %T does not implement auth.TwoFactorUpdater[%v]: embed auth.ModelUsers or add UpdateTwoFactor", users, reflect.TypeFor[U]())
	}
	return updater, nil
}

// credentialsOf returns nil for a user without two-factor authentication.
func credentialsOf(user Authenticatable) *TwoFactorCredentials {
	if tf, ok := user.(TwoFactorAuthenticatable); ok {
		if c := tf.TwoFactorCredentials(); c != nil && c.stored != "" {
			return c
		}
	}
	return nil
}

// twoFactorIdentity is what a fingerprint holds of two-factor authentication, or "". It
// changes when that is turned on or off, but not when a code is used.
func twoFactorIdentity(user Authenticatable) string {
	if c := credentialsOf(user); c != nil {
		return c.id()
	}
	return generation(user.AuthRememberToken())
}

// generation returns the start of a remember token that DisableTwoFactor wrote and that a
// logout keeps, or "". With it no fingerprint from before two-factor authentication fits again.
func generation(token string) string {
	if gen, _, ok := strings.Cut(token, ":"); ok {
		return gen
	}
	return ""
}

// rotateToken returns a new remember token for user.
func rotateToken(user Authenticatable) string {
	if gen := generation(user.AuthRememberToken()); gen != "" {
		return gen + ":" + newToken()
	}
	return newToken()
}

// pendingLogin is the login that waits for a code in the session.
type pendingLogin struct {
	User        string `json:"user"`
	Fingerprint string `json:"fingerprint"`
	Remember    bool   `json:"remember"`
	Expires     int64  `json:"expires"`
}

func (g *guard[U]) loginWithTwoFactor(ctx context.Context, user *U, remember bool) error {
	if user == nil || credentialsOf(*user) == nil {
		return g.login(ctx, user, remember)
	}
	// Whoever was logged in is not any more, but the rest of the session stays.
	if err := session.SetUser(ctx, ""); err != nil {
		return err
	}
	session.Forget(ctx, fingerprintKey, confirmationKey, setupKey)
	g.forgetRememberCookie()
	g.set(nil, false, "")
	session.Put(ctx, challengeKey, pendingLogin{
		User: (*user).AuthIdentifier(), Fingerprint: fingerprint(*user), Remember: remember,
		Expires: core.Now(ctx).Add(challengeFor).Unix(),
	})
	dispatch(ctx, TwoFactorChallenged[U]{User: *user})
	return ErrTwoFactorRequired
}

// challenged returns the user whose login waits for a code, or nil.
func (g *guard[U]) challenged(ctx context.Context) (user *U, remember bool, err error) {
	c, ok := session.Value[pendingLogin](ctx, challengeKey)
	if !ok {
		return nil, false, nil
	}
	if core.Now(ctx).Unix() < c.Expires {
		user, err := Found(g.users.Find(ctx, c.User))
		if err != nil {
			return nil, false, err
		}
		if user != nil && equal(c.Fingerprint, fingerprint(*user)) {
			return user, c.Remember, nil
		}
	}
	session.Forget(ctx, challengeKey)
	return nil, false, nil
}

func (g *guard[U]) completeTwoFactorChallenge(ctx context.Context, code string) error {
	user, remember, err := g.challenged(ctx)
	if err != nil {
		return err
	}
	if user == nil {
		return core.ChannelError(channel.Key{}, core.CategoryUnauthenticated, "unauthenticated", expiredChallenge)
	}
	updated, err := useCode(ctx, g.users, user, code)
	if err != nil {
		return err
	}
	return g.login(ctx, updated, remember)
}

// useCode marks code as used and returns the updated user.
func useCode[U Authenticatable](ctx context.Context, users Users[U], user *U, code string) (*U, error) {
	key, err := limitCodes(ctx, user, "login")
	if err != nil {
		return nil, err
	}
	updater, err := updaterOf(users)
	if err != nil {
		return nil, err
	}
	stored := credentialsOf(*user)
	if stored == nil {
		return nil, invalid("code", invalidCode)
	}
	plain, err := stored.open(ctx)
	if err != nil {
		return nil, err
	}
	var updated *U
	recovery, ok := plain.use(core.Now(ctx), strings.TrimSpace(code))
	if ok {
		next, err := plain.seal(ctx, stored.id())
		if err != nil {
			return nil, err
		}
		if updated, err = updater.UpdateTwoFactor(ctx, user, TwoFactorUpdate{credentials: next}); err != nil {
			return nil, err
		}
	}
	if updated == nil { // also when another request used the code at the same time
		dispatch(ctx, TwoFactorFailed[U]{User: *user})
		return nil, invalid("code", invalidCode)
	}
	if err := cache.Clear(ctx, twoFactorThrottle, key); err != nil {
		return nil, err
	}
	if recovery {
		dispatch(ctx, RecoveryCodeUsed[U]{User: *updated, Remaining: len(plain.RecoveryCodes)})
	}
	return updated, nil
}

// limitCodes counts an attempt of user and returns the key to clear once the code is right.
func limitCodes[U Authenticatable](ctx context.Context, user *U, purpose string) (key string, err error) {
	key = purpose + ":" + (*user).AuthIdentifier()
	wait, err := hit(ctx, twoFactorThrottle, key, "code", tooManyConfirmations, defaultLimit)
	if wait > 0 {
		dispatch(ctx, TwoFactorThrottled[U]{User: *user, RetryAfter: wait})
	}
	return key, err
}

// twoFactorUser returns the logged-in user, whose model must have two-factor authentication.
func (g *guard[U]) twoFactorUser() (*U, TwoFactorAuthenticatable, error) {
	user := g.currentUser()
	if user == nil {
		return nil, nil, Unauthenticated{}
	}
	tf, ok := any(*user).(TwoFactorAuthenticatable)
	if !ok {
		return nil, nil, fmt.Errorf("auth: %T does not implement auth.TwoFactorAuthenticatable: add TwoFactorCredentials and TwoFactorAccount on value receivers", *user)
	}
	return user, tf, nil
}

func (g *guard[U]) enableTwoFactor(ctx context.Context) error {
	_, tf, err := g.twoFactorUser()
	if err != nil || credentialsOf(tf) != nil || session.Has(ctx, setupKey) {
		return err
	}
	sealed, err := seal(ctx, sealedSetup, pendingSetup{Secret: newAuthenticatorSecret(), Account: tf.TwoFactorAccount()})
	if err != nil {
		return err
	}
	session.Put(ctx, setupKey, sealed)
	return nil
}

// pendingSetupOf returns the setup in the session, or nil.
func pendingSetupOf(ctx context.Context) (*pendingSetup, error) {
	sealed, ok := session.Value[string](ctx, setupKey)
	if !ok {
		return nil, nil
	}
	setup, err := unseal[pendingSetup](ctx, sealedSetup, sealed)
	if err != nil {
		return nil, fmt.Errorf("auth: the two-factor setup can't be read: %w", err)
	}
	return &setup, nil
}

func (g *guard[U]) confirmTwoFactor(ctx context.Context, code string) error {
	user, tf, err := g.twoFactorUser()
	if err != nil {
		return err
	}
	setup, err := pendingSetupOf(ctx)
	if err != nil {
		return err
	}
	if setup == nil {
		return invalid("code", invalidCode)
	}
	key, err := limitCodes(ctx, user, "setup")
	if err != nil {
		return err
	}
	step, ok := matchCode(setup.Secret, core.Now(ctx), strings.TrimSpace(code))
	if !ok || credentialsOf(tf) != nil {
		return invalid("code", invalidCode)
	}
	created, err := newCredentials(ctx, setup.Secret, step)
	if err != nil {
		return err
	}
	updated, err := g.changeTwoFactor(ctx, user, TwoFactorUpdate{credentials: created})
	if err != nil {
		return err
	}
	if err := cache.Clear(ctx, twoFactorThrottle, key); err != nil {
		return err
	}
	dispatch(ctx, TwoFactorEnabled[U]{User: *updated})
	dispatch(ctx, RecoveryCodesGenerated[U]{User: *updated})
	return nil
}

func (g *guard[U]) recoveryCodes(ctx context.Context) ([]string, error) {
	_, tf, err := g.twoFactorUser()
	if err != nil {
		return nil, err
	}
	if c := credentialsOf(tf); c != nil {
		return c.RecoveryCodes(ctx)
	}
	return nil, nil
}

func (g *guard[U]) regenerateRecoveryCodes(ctx context.Context) error {
	user, tf, err := g.twoFactorUser()
	if err != nil {
		return err
	}
	stored := credentialsOf(tf)
	if stored == nil {
		return nil
	}
	plain, err := stored.open(ctx)
	if err != nil {
		return err
	}
	plain.RecoveryCodes = newRecoveryCodes()
	next, err := plain.seal(ctx, stored.id())
	if err != nil {
		return err
	}
	updated, err := g.changeTwoFactor(ctx, user, TwoFactorUpdate{credentials: next})
	if err != nil {
		return err
	}
	dispatch(ctx, RecoveryCodesGenerated[U]{User: *updated})
	return nil
}

func (g *guard[U]) disableTwoFactor(ctx context.Context) error {
	user, tf, err := g.twoFactorUser()
	if err != nil {
		return err
	}
	session.Forget(ctx, setupKey)
	if credentialsOf(tf) == nil {
		return nil
	}
	updated, err := g.changeTwoFactor(ctx, user, TwoFactorUpdate{rememberToken: rand.Text() + ":" + newToken()})
	if err != nil {
		return err
	}
	dispatch(ctx, TwoFactorDisabled[U]{User: *updated})
	return nil
}

// changeTwoFactor stores update for the logged-in user. Turning two-factor authentication on
// or off changes the fingerprint, so this session gets the new one and the others end.
func (g *guard[U]) changeTwoFactor(ctx context.Context, user *U, update TwoFactorUpdate) (*U, error) {
	updater, err := updaterOf(g.users)
	if err != nil {
		return nil, err
	}
	updated, err := updater.UpdateTwoFactor(ctx, user, update)
	if err != nil {
		return nil, err
	}
	if updated == nil {
		return nil, core.ChannelError(channel.Key{}, core.CategoryConflict, "two_factor_changed", settingsChanged)
	}
	token := g.rememberToken(ctx, *user)
	if (credentialsOf(*user) == nil) != update.IsDisable() {
		confirmed, ok := session.Value[confirmation](ctx, confirmationKey)
		if err := startSession(ctx, *updated); err != nil {
			return nil, err
		}
		if ok { // the user is still the one who confirmed their password
			session.Put(ctx, confirmationKey, confirmed)
		}
		session.Forget(ctx, setupKey)
		if err := session.DestroyOtherSessions(ctx, (*updated).AuthIdentifier()); err != nil {
			return nil, err
		}
		if token != "" {
			token = (*updated).AuthRememberToken()
			cookie, err := g.sealRememberCookie(ctx, *updated, token)
			if err != nil {
				return nil, err
			}
			g.sendRememberCookie(cookie)
		}
	}
	g.set(updated, g.viaRemember(), token)
	return updated, nil
}

// UpdateTwoFactor implements TwoFactorUpdater with the column two_factor. It leaves updated_at
// alone, as UpdateRememberToken does.
func (m ModelUsers[U]) UpdateTwoFactor(ctx context.Context, user *U, update TwoFactorUpdate) (updated *U, err error) {
	id := (*user).AuthIdentifier()
	// Compared here, since the password of a user without one may be NULL.
	err = db.Transaction(ctx, func(ctx context.Context) error {
		stored, err := model.Query[U]().Where(db.Eq("id", id)).ForUpdate().First(ctx)
		if err != nil || stored.AuthPassword() != (*user).AuthPassword() || !sameCredentials(stored, *user) {
			return err
		}
		values := db.Values{"two_factor": nil}
		if update.IsDisable() {
			values["remember_token"] = update.RememberToken()
		} else {
			values["two_factor"] = update.Credentials()
		}
		if _, err := userTable(user).Where(db.Eq("id", id)).Update(ctx, values); err != nil {
			return err
		}
		updated, err = m.Find(ctx, id)
		return err
	})
	return Found(updated, err)
}

func sameCredentials(a, b Authenticatable) bool {
	x, y := credentialsOf(a), credentialsOf(b)
	if x == nil || y == nil {
		return x == y
	}
	return *x == *y
}
