package auth

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"golang.org/x/text/unicode/norm"

	"github.com/go-origo/origo/cache"
	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/hash"
	"github.com/go-origo/origo/internal/channel"
	"github.com/go-origo/origo/session"
)

const (
	// rememberCookie holds a remembered login, encrypted.
	rememberCookie = "remember_web"
	// sealedAs starts what the cookie encrypts, so that another value the app encrypted
	// with HASH_KEY is not taken for one.
	sealedAs = rememberCookie + "|"
	// fingerprintKey is the session key of the fingerprint of the user's password.
	fingerprintKey = "_auth.web.fingerprint"
	// The names of the limits in the cache: loginThrottle counts what a client sends as a
	// login, accountThrottle the account it finds, and passwordThrottle the password checks
	// of a logged-in user.
	loginThrottle    = "login"
	accountThrottle  = "login_account"
	passwordThrottle = "password"

	failed         = "These credentials do not match our records."
	throttled      = "Too many login attempts. Please try again in %d %s."
	wrongPassword  = "The provided password is incorrect."
	tooManyGuesses = "Too many attempts. Please try again in %d %s."
)

// defaultLimit is the limit of Attempt and Validate, and of the password checks of a
// logged-in user.
var defaultLimit = cache.Limit{Max: 5, Per: time.Minute}

// Attempt checks login and password and logs the user in with the session. With
// remember, a cookie logs them in again after the session ends; it is encrypted, which
// needs HASH_KEY. A user with two-factor authentication is not logged in yet: Attempt then
// returns ErrTwoFactorRequired, and CompleteTwoFactorChallenge finishes the login.
//
// It allows five attempts per minute for each login and core.ClientNetwork: see
// AttemptThrottled, which changes the limit. Behind a reverse proxy, put middleware.RealIP
// with the proxy's addresses in web.Config.Middleware: without it every client has the
// network of the proxy, and anyone can keep a login blocked with five attempts per minute.
//
// For wrong credentials it returns a validation error on Config.Username: "These
// credentials do not match our records." An unknown login takes as long as a wrong
// password. A login gives the session a new ID. It also stores the password hash again
// when the hash configuration changed, which ends the user's other sessions and remember
// cookies as a new password does. Attempt returns an error where there is no session,
// such as on MCP, or on WebSocket, where it is read-only, and one of core.CategoryInvalid,
// 400 on HTTP, for a request with an Authorization header in an app with Config.Tokens.
//
// A command returns these errors without declaring them, but only declared ones are in the
// OpenAPI document: declare cache.TooManyAttempts for the 429, and add the 422, whose code
// is one of origo's own, with OnOpenAPI.
func Attempt(ctx context.Context, login, password string, remember bool) error {
	return AttemptThrottled(ctx, login, password, remember, defaultLimit)
}

// AttemptThrottled is Attempt with another limit, counted for each login and
// core.ClientNetwork. The count ignores case, accents and the spaces around the login,
// and different limits count apart. The account it finds has a count of its own, so that a
// login to a similar one does not clear it. Over the limit it returns an error of
// core.CategoryLimited on Config.Username without checking the password, which HTTP
// answers with 429 and Retry-After; the right password clears the count. Retry-After is
// set on the response of the command that calls it, not on the error: a Command.Call of
// that command loses it, and a command that handles the error keeps it. The count is in
// origo/cache: several instances need a driver that they share, and when it fails, so
// does the login.
//
//	err := auth.AttemptThrottled(ctx, in.Email, in.Password, in.Remember, cache.Limit{Max: 3, Per: time.Minute})
func AttemptThrottled(ctx context.Context, login, password string, remember bool, limit cache.Limit) error {
	g, err := sessionOf(ctx, "Attempt")
	if err != nil {
		return err
	}
	return g.attempt(ctx, login, password, remember, limit)
}

// Validate returns the user with this login and password without logging them in, or
// nil. Follow it with Login to decide yourself what a failed login does. It needs no
// session and never changes the stored hash. It does not ask for a two-factor code: follow it
// with LoginWithTwoFactor or VerifyTwoFactor. It counts within the limit of Attempt, and
// returns the same error over it.
func Validate[U Authenticatable](ctx context.Context, login, password string) (*U, error) {
	users, err := usersOf[U](ctx)
	if err != nil {
		return nil, err
	}
	count, err := limitLogin(ctx, login, defaultLimit)
	if err != nil {
		return nil, err
	}
	user, valid, err := validate(ctx, users, count, password, false)
	if err != nil || !valid {
		return nil, err
	}
	return user, nil
}

// Login logs user in with the session without checking a password or asking for a two-factor
// code, such as after a registration: see LoginWithTwoFactor. remember is as in Attempt;
// without it, a remember cookie of the browser is removed, so that the user it is for does
// not come back when this session ends. It returns an error where Attempt does.
func Login[U Authenticatable](ctx context.Context, user *U, remember bool) error {
	c, err := sessionOf(ctx, "Login")
	if err != nil {
		return err
	}
	g, ok := c.(*guard[U])
	if !ok {
		return errOtherUser
	}
	return g.login(ctx, user, remember)
}

// Logout logs the user out, ends the session, and ends their remember cookies on every
// device.
func Logout(ctx context.Context) error {
	g, err := sessionOf(ctx, "Logout")
	if err != nil {
		return err
	}
	return g.logout(ctx)
}

// LogoutCurrentDevice is Logout, but the remember cookies of the user's other devices
// go on working.
func LogoutCurrentDevice(ctx context.Context) error {
	g, err := sessionOf(ctx, "LogoutCurrentDevice")
	if err != nil {
		return err
	}
	return g.logoutCurrentDevice(ctx)
}

// LogoutOtherDevices checks that password is the logged-in user's and stores its hash
// again, which ends their other sessions and remember cookies as UpdatePassword does. For
// a wrong password it returns a validation error on "password": "The provided password is
// incorrect." It counts within the limit of CurrentPassword, and returns the same error
// over it. It returns Unauthenticated where UpdatePassword does.
func LogoutOtherDevices(ctx context.Context, password string) error {
	g, err := sessionOf(ctx, "LogoutOtherDevices")
	if err != nil {
		return err
	}
	return g.logoutOtherDevices(ctx, password)
}

// UpdatePassword stores a new password for the logged-in user. This session stays
// logged in; every other session and remember cookie stops working, also when the
// password is the same as before, and the WebSocket connections of all the user's
// sessions close. It returns Unauthenticated for a guest, and when another request changed
// the password meanwhile, which ended this session.
//
// A caller with a personal access token may change the password too, on every channel, and
// ends all the user's sessions; tokens go on working. Without a session or a token it returns
// an error, as Attempt does.
func UpdatePassword(ctx context.Context, password string) error {
	g := find(ctx)
	if g == nil || g.access() == nil {
		var err error
		if g, err = sessionOf(ctx, "UpdatePassword"); err != nil {
			return err
		}
	}
	return g.updatePassword(ctx, password)
}

// CheckPassword reports whether password is the logged-in user's. It is false for a
// guest, and panics where User does. It has no limit: a command that shows the result lets
// whoever has a stolen session guess the password, which CurrentPassword limits.
func CheckPassword(ctx context.Context, password string) bool {
	return currentOf(ctx).checkPassword(ctx, password)
}

// CurrentPassword checks that a field of the input holds the logged-in user's password.
// Return it from the input's Validate method:
//
//	func (in UpdatePasswordInput) Validate(ctx context.Context) error {
//		return auth.CurrentPassword(ctx, "current_password", in.CurrentPassword)
//	}
//
// It allows five attempts per minute for each user and core.ClientNetwork, counted together
// with LogoutOtherDevices and ConfirmPassword, and apart from logins. Over the limit it
// returns an error as AttemptThrottled does, on field; the right password clears the count.
func CurrentPassword(ctx context.Context, field, password string) error {
	valid, err := currentOf(ctx).verifyPassword(ctx, field, password)
	if err != nil || valid {
		return err
	}
	return core.FieldError{Field: field, Message: "The password is incorrect."}
}

// current is a guard without its user type.
type current interface {
	userID() string
	viaRemember() bool
	requireSession(operation string) error
	attempt(ctx context.Context, login, password string, remember bool, limit cache.Limit) error
	logout(ctx context.Context) error
	logoutCurrentDevice(ctx context.Context) error
	logoutOtherDevices(ctx context.Context, password string) error
	updatePassword(ctx context.Context, password string) error
	checkPassword(ctx context.Context, password string) bool
	verifyPassword(ctx context.Context, field, password string) (bool, error)
	confirmPassword(ctx context.Context, password string) error
	markPasswordConfirmed(ctx context.Context) error
	passwordConfirmed(ctx context.Context, within time.Duration) bool
	access() *PersonalAccessToken
	tokenRefused() bool
	twoFactor
}

// guard is the authentication of one call. WithUser and the request guards make one
// with only a user, and an Authorization header one of tokenGuard.
type guard[U Authenticatable] struct {
	st        *state
	users     Users[U]
	visit     *visit
	noSession error // why the session can't log anybody in or out, or nil
	acting    bool  // WithUser logged the user in

	mu          sync.Mutex
	user        *U
	remembered  bool
	token       string // the remember token this request's cookie holds
	accessToken *PersonalAccessToken
	refused     bool // the request has a token that is not valid
}

// errAuthorization is why an HTTP request has no session although the client could use one.
var errAuthorization = fmt.Errorf("the request has an Authorization header: %w", session.ErrNoSession)

// tokenGuard returns the guard of a request with an Authorization header, which
// authenticate reads.
func tokenGuard[U Authenticatable](ctx context.Context, users Users[U]) *guard[U] {
	g := &guard[U]{users: users, noSession: session.ErrNoSession}
	if core.Current(ctx).Channel == "http" {
		g.noSession = errAuthorization
	}
	return g
}

func (g *guard[U]) access() *PersonalAccessToken {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.accessToken
}

func (g *guard[U]) tokenRefused() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.refused
}

func (g *guard[U]) currentUser() *U {
	if g.visit != nil && g.visit.session != nil {
		g.visit.session.Vary()
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.user == nil {
		return nil
	}
	c := *g.user
	return &c
}

func (g *guard[U]) set(user *U, remembered bool, token string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.user, g.remembered, g.token = user, remembered, token
}

func (g *guard[U]) refresh(user *U) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.user != nil && user != nil && (*g.user).AuthIdentifier() == (*user).AuthIdentifier() {
		c := *user
		g.user = &c
	}
}

func (g *guard[U]) userID() string {
	if user := g.currentUser(); user != nil {
		return (*user).AuthIdentifier()
	}
	return ""
}

func (g *guard[U]) viaRemember() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.remembered
}

func (g *guard[U]) requireSession(operation string) error {
	switch {
	case g.noSession == nil:
		return nil
	case errors.Is(g.noSession, errAuthorization): // the client's mistake, not the app's
		return core.ChannelError(channel.Key{}, core.CategoryInvalid, "session_required", "This action uses the session: send the request without an Authorization header.")
	}
	return needsSession(operation, g.noSession)
}

// load finds the user of the session, or else of the remember cookie. On WebSocket the
// session is read-only: one that no longer holds is a guest's, and the remember cookie
// is not used, since the handshake's would survive a logout.
func (g *guard[U]) load(ctx context.Context) error {
	s, _ := ctx.Value(channel.BrowserSessionKey{}).(browserSession)
	if s == nil {
		if g.visit != nil && errors.Is(g.noSession, session.ErrReadOnly) {
			// The session of a connection hides itself when its store fails. That is not a
			// guest.
			return fmt.Errorf("auth: the session of the connection can't be checked: %w", session.ErrNoSession)
		}
		return nil
	}
	id, raw := s.Peek(fingerprintKey)
	if id != "" {
		user, err := Found(g.users.Find(ctx, id))
		if err != nil {
			return err
		}
		var print string
		if user != nil && channel.UnmarshalJSON(raw, &print) == nil && equal(print, fingerprint(*user)) {
			g.set(user, false, "")
			dispatch(ctx, UserAuthenticated[U]{User: *user})
			return nil
		}
		if g.noSession != nil {
			return nil //nolint:nilerr // it says that the session can't change, not that this failed
		}
		// The user is gone, or their password changed since this session logged in. This
		// may be an old request of the browser that changed it, so its cookies stay.
		if err := s.Drop(); err != nil {
			return err
		}
		if user != nil {
			dispatch(ctx, CurrentDeviceLoggedOut[U]{User: *user})
		}
		return nil
	}
	if g.noSession != nil {
		return nil //nolint:nilerr // as above
	}
	sent, ok := g.sent(ctx)
	if !ok {
		return nil
	}
	forget := func() {
		if !s.Sent() { // as above: next to a session cookie, another request may have renewed both
			g.forgetRememberCookie()
		}
	}
	if sent.Expires <= core.Now(ctx).Unix() {
		forget()
		return nil
	}
	user, err := Found(g.users.Find(ctx, sent.ID))
	if err != nil {
		return err
	}
	if user == nil || sent.Token == "" || !equal(sent.Token, (*user).AuthRememberToken()) || !equal(sent.Fingerprint, fingerprint(*user)) {
		forget()
		return nil
	}
	if err := startSession(ctx, *user); err != nil {
		return err
	}
	g.set(user, true, sent.Token)
	dispatch(ctx, LoggedIn[U]{User: *user, Remember: true})
	return nil
}

func (g *guard[U]) attempt(ctx context.Context, login, password string, remember bool, limit cache.Limit) error {
	count, err := limitLogin(ctx, login, limit)
	if err != nil {
		return err
	}
	dispatch(ctx, AttemptingLogin{Login: login, Remember: remember})
	user, valid, err := validate(ctx, g.users, count, password, true)
	if err != nil {
		return err
	}
	if !valid {
		dispatch(ctx, LoginFailed[U]{User: user, Login: login})
		return invalid(g.st.cfg.Username, failed)
	}
	return g.loginWithTwoFactor(ctx, user, remember)
}

// loginCount counts an attempt twice within limit: by the folded login, before any query,
// and by the account, which the owner of another account that folds to the same login can't
// clear.
type loginCount struct {
	login, field string
	limit        cache.Limit
	key, account string // in the cache
}

// limitLogin counts an attempt for login.
func limitLogin(ctx context.Context, login string, limit cache.Limit) (*loginCount, error) {
	st, err := module.From(ctx)
	if err != nil {
		return nil, err
	}
	c := &loginCount{login: login, field: st.cfg.Username, limit: limit}
	c.key = c.keyOf(ctx, foldLogin(login))
	if err := c.hit(ctx, ctx, loginThrottle, c.key); err != nil {
		return nil, err
	}
	return c, nil
}

func (c *loginCount) keyOf(ctx context.Context, who string) string {
	return fmt.Sprintf("%d/%s:%s|%s", c.limit.Max, c.limit.Per, who, core.ClientNetwork(ctx))
}

// hitAccount counts the attempt for user, or for the login as it was sent when user is nil:
// without that, the time and the refusals would tell which accounts exist. So would the
// X-RateLimit headers, for two spellings of the login of one account.
func (c *loginCount) hitAccount(ctx context.Context, user Authenticatable) error {
	who := "login:" + c.login
	if user != nil {
		who = "id:" + user.AuthIdentifier()
	}
	c.account = c.keyOf(ctx, who)
	return c.hit(ctx, core.WithoutResponseHeaders(channel.Key{}, ctx), accountThrottle, c.account)
}

// hit counts with the ctx counting, which decides whether the X-RateLimit headers are set.
func (c *loginCount) hit(ctx, counting context.Context, name, key string) error {
	wait, err := hit(counting, name, key, c.field, throttled, c.limit)
	if wait > 0 {
		core.SetResponseHeader(ctx, "Retry-After", strconv.Itoa(int(wait/time.Second)))
		dispatch(ctx, LoginThrottled{Login: c.login, IP: clientIP(ctx), RetryAfter: wait})
	}
	return err
}

// clear forgets the attempts for the login and the account once the password is right.
func (c *loginCount) clear(ctx context.Context) error {
	if err := cache.Clear(ctx, accountThrottle, c.account); err != nil {
		return err
	}
	return cache.Clear(ctx, loginThrottle, c.key)
}

// hit counts an attempt of key within limits. Over it, the error is on field with format,
// which takes the number and its unit, and wait is how long to wait.
func hit(ctx context.Context, name, key, field, format string, limits ...cache.Limit) (wait time.Duration, err error) {
	err = cache.Hit(ctx, name, key, limits...)
	e, ok := errors.AsType[cache.TooManyAttempts](err)
	if !ok {
		return 0, err
	}
	seconds, unit := max(e.RetryAfter, 1), "seconds"
	if seconds == 1 {
		unit = "second"
	}
	core.SetResponseHeader(ctx, "Retry-After", strconv.Itoa(seconds))
	message := fmt.Sprintf(format, seconds, unit)
	return time.Duration(seconds) * time.Second, core.ChannelError(channel.Key{}, core.CategoryLimited, "too_many_attempts", message,
		core.FieldError{Field: field, Message: message})
}

// invalid is a validation error on field. Laravel answers those with 422.
func invalid(field, message string) error {
	err := core.ValidationErrors(core.FieldError{Field: field, Message: message})
	if e, ok := errors.AsType[*core.Error](err); ok {
		e.Tag = `http:"status=422"`
	}
	return err
}

// foldLogin makes one key of the spellings a database may treat as the same login: it
// drops case, accents and invisible characters. Other alphabets stay as they are.
func foldLogin(login string) string {
	return latin.Replace(strings.ToLower(strings.Map(func(r rune) rune {
		if unicode.In(r, unicode.Mn, unicode.Cf) {
			return -1
		}
		return r
	}, norm.NFKD.String(strings.TrimSpace(login)))))
}

// latin holds the letters that NFKD does not split into a letter and an accent.
var latin = strings.NewReplacer("ł", "l", "ø", "o", "đ", "d", "ð", "d", "ħ", "h", "ŧ", "t", "ı", "i",
	"ß", "ss", "æ", "ae", "œ", "oe", "þ", "th")

// validate also returns the account of a wrong password, for LoginFailed. rehash renews an
// old hash, which ends the user's sessions.
func validate[U Authenticatable](ctx context.Context, users Users[U], count *loginCount, password string, rehash bool) (*U, bool, error) {
	user, err := Found(users.FindForLogin(ctx, count.login))
	if err != nil {
		return nil, false, err
	}
	var account Authenticatable
	if user != nil {
		account = *user
	}
	if err := count.hitAccount(ctx, account); err != nil {
		return nil, false, err
	}
	valid, read := false, false
	if user != nil {
		valid, read = matches(ctx, *user, password)
	}
	if !valid {
		if !read {
			// The work of a real check, so that the time does not tell which accounts exist.
			_, _ = hash.Make(ctx, password[:min(len(password), 72)])
		}
		return user, false, nil
	}
	if old, err := hash.NeedsRehash(ctx, (*user).AuthPassword()); err != nil {
		return nil, false, err
	} else if old && rehash {
		// Make refuses only a password too long for bcrypt, whose old hash still works.
		if hashed, err := hash.Make(ctx, password); err == nil {
			// When it changes nothing, another request changed the password, or only renewed
			// the hash as this one does.
			if _, err := users.UpdatePassword(ctx, user, hashed); err != nil {
				return nil, false, err
			}
			fresh, err := Found(users.Find(ctx, (*user).AuthIdentifier()))
			if err != nil || fresh == nil {
				return nil, false, err
			}
			if !stores(ctx, *fresh, hashed, password) {
				return user, false, nil
			}
			user = fresh
		}
	}
	if err := count.clear(ctx); err != nil {
		return nil, false, err
	}
	dispatch(ctx, CredentialsValidated[U]{User: *user})
	return user, true, nil
}

// stores reports whether user, read after a write of hashed, still has password: another
// request may have changed it between the two, and nobody may log in with what it is now.
func stores(ctx context.Context, user Authenticatable, hashed, password string) bool {
	if user.AuthPassword() == hashed {
		return true
	}
	valid, _ := matches(ctx, user, password)
	return valid
}

func (g *guard[U]) login(ctx context.Context, user *U, remember bool) error {
	if user == nil {
		return errors.New("auth: Login needs a user, not nil")
	}
	c := *user
	token, cookie := "", ""
	if remember {
		isNew := false
		if token = c.AuthRememberToken(); token == "" {
			token, isNew = newToken(), true
		}
		// First, since it fails without HASH_KEY, and a failed login must change nothing.
		var err error
		if cookie, err = g.sealRememberCookie(ctx, c, token); err != nil {
			return err
		}
		if isNew {
			if err := g.users.UpdateRememberToken(ctx, user, token); err != nil {
				return err
			}
		}
	}
	if err := startSession(ctx, c); err != nil {
		return err
	}
	session.Forget(ctx, setupKey, challengeKey)
	if remember {
		g.sendRememberCookie(cookie)
	} else {
		g.forgetRememberCookie()
	}
	g.set(&c, false, token)
	dispatch(ctx, LoggedIn[U]{User: c, Remember: remember})
	dispatch(ctx, UserAuthenticated[U]{User: c})
	return nil
}

func (g *guard[U]) logout(ctx context.Context) error {
	user := g.currentUser()
	if user != nil {
		if err := g.users.UpdateRememberToken(ctx, user, rotateToken(*user)); err != nil {
			return err
		}
	}
	if err := g.clearSession(ctx); err != nil {
		return err
	}
	if user != nil {
		dispatch(ctx, LoggedOut[U]{User: *user})
	}
	return nil
}

func (g *guard[U]) logoutCurrentDevice(ctx context.Context) error {
	user := g.currentUser()
	if err := g.clearSession(ctx); err != nil {
		return err
	}
	if user != nil {
		dispatch(ctx, CurrentDeviceLoggedOut[U]{User: *user})
	}
	return nil
}

func (g *guard[U]) logoutOtherDevices(ctx context.Context, password string) error {
	if g.currentUser() == nil {
		return Unauthenticated{}
	}
	valid, err := g.verifyPassword(ctx, "password", password)
	if err != nil {
		return err
	}
	if !valid {
		return invalid("password", wrongPassword)
	}
	return g.updatePassword(ctx, password)
}

func (g *guard[U]) clearSession(ctx context.Context) error {
	if err := session.Invalidate(ctx); err != nil {
		return err
	}
	g.forgetRememberCookie()
	g.set(nil, false, "")
	return nil
}

func (g *guard[U]) checkPassword(ctx context.Context, password string) bool {
	user := g.currentUser()
	if user == nil {
		return false
	}
	valid, _ := matches(ctx, *user, password)
	return valid
}

// verifyPassword is checkPassword within the limit that every check of the logged-in user's
// password shares, or whoever has a stolen session could guess it. Over the limit it returns
// an error on field.
func (g *guard[U]) verifyPassword(ctx context.Context, field, password string) (bool, error) {
	user := g.currentUser()
	if user == nil {
		return false, nil
	}
	key := fmt.Sprintf("%s|%s", (*user).AuthIdentifier(), core.ClientNetwork(ctx))
	if _, err := hit(ctx, passwordThrottle, key, field, tooManyGuesses, defaultLimit); err != nil {
		return false, err
	}
	if valid, _ := matches(ctx, *user, password); !valid {
		return false, nil
	}
	return true, cache.Clear(ctx, passwordThrottle, key)
}

// matches reports whether password is the user's, and whether there was a hash it could
// read, so that the check took its time.
func matches(ctx context.Context, user Authenticatable, password string) (valid, read bool) {
	if user.AuthPassword() == "" {
		return false, false
	}
	ok, err := hash.Check(ctx, password, user.AuthPassword())
	if err != nil {
		slog.ErrorContext(ctx, "auth: the password hash of a user can't be read", "user", user.AuthIdentifier(), "error", err)
	}
	return ok && err == nil, err == nil
}

func (g *guard[U]) updatePassword(ctx context.Context, password string) error {
	user := g.currentUser()
	if user == nil {
		return Unauthenticated{}
	}
	hashed, err := hash.Make(ctx, password)
	if err != nil {
		return err
	}
	updated, err := g.users.UpdatePassword(ctx, user, hashed)
	if err != nil {
		return err
	}
	if !updated {
		return Unauthenticated{}
	}
	fresh, err := Found(g.users.Find(ctx, (*user).AuthIdentifier()))
	if err != nil {
		return err
	}
	byToken := g.access() != nil
	if fresh == nil {
		if byToken {
			g.mu.Lock()
			g.user, g.accessToken = nil, nil
			g.mu.Unlock()
			return nil
		}
		return g.logout(ctx)
	}
	if !stores(ctx, *fresh, hashed, password) {
		return Unauthenticated{}
	}
	if byToken {
		// The new fingerprint ends the sessions at their next request.
		if err := closeConnections(ctx, channel.UserConnections((*fresh).AuthIdentifier())); err != nil {
			return err
		}
		g.set(fresh, false, "")
		dispatch(ctx, OtherDevicesLoggedOut[U]{User: *fresh})
		return nil
	}
	// The new fingerprint keeps this session logged in and ends the others, which a store
	// that knows the user of a session also deletes.
	if err := startSession(ctx, *fresh); err != nil {
		return err
	}
	if err := session.DestroyOtherSessions(ctx, (*fresh).AuthIdentifier()); err != nil {
		return err
	}
	token := g.rememberToken(ctx, *fresh)
	if token != "" {
		cookie, err := g.sealRememberCookie(ctx, *fresh, token)
		if err != nil {
			return err
		}
		g.sendRememberCookie(cookie)
	}
	g.set(fresh, g.viaRemember(), token)
	dispatch(ctx, OtherDevicesLoggedOut[U]{User: *fresh})
	return nil
}

// startSession gives the session a new ID, so that one planted before the login is
// worth nothing, and stores the user in it.
func startSession(ctx context.Context, user Authenticatable) error {
	if err := session.SetUser(ctx, user.AuthIdentifier()); err != nil {
		return err
	}
	session.Put(ctx, fingerprintKey, fingerprint(user))
	session.Forget(ctx, confirmationKey) // a login is not a confirmation, as in Laravel
	return nil
}

// remembered is the value of the remember cookie. It carries its own expiry, since the
// browser decides how long it keeps the cookie.
type remembered struct {
	ID          string `json:"id"`
	Token       string `json:"token"`
	Fingerprint string `json:"fingerprint"`
	Expires     int64  `json:"expires"`
}

// sent returns the remember cookie of the request, if the app can read it.
func (g *guard[U]) sent(ctx context.Context) (remembered, bool) {
	var r remembered
	if g.visit.sent == "" {
		return r, false
	}
	sealed, err := base64.RawURLEncoding.DecodeString(g.visit.sent)
	if err != nil {
		return r, false
	}
	plain, err := hash.Decrypt(ctx, sealed)
	value, ok := bytes.CutPrefix(plain, []byte(sealedAs))
	return r, err == nil && ok && json.Unmarshal(value, &r) == nil
}

func (g *guard[U]) sealRememberCookie(ctx context.Context, user U, token string) (string, error) {
	plain, err := json.Marshal(remembered{
		ID: user.AuthIdentifier(), Token: token, Fingerprint: fingerprint(user),
		Expires: core.Now(ctx).Add(g.st.cfg.RememberFor).Unix(),
	})
	if err != nil {
		return "", err
	}
	sealed, err := hash.Encrypt(ctx, append([]byte(sealedAs), plain...))
	if err != nil {
		return "", fmt.Errorf("auth: the remember cookie is encrypted: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(sealed), nil
}

func (g *guard[U]) sendRememberCookie(value string) {
	g.visit.remember(value, int(g.st.cfg.RememberFor/time.Second))
}

func (g *guard[U]) forgetRememberCookie() {
	g.mu.Lock()
	token := g.token
	g.mu.Unlock()
	if g.visit.sent != "" || token != "" {
		g.visit.remember("", -1)
	}
}

// rememberToken returns the token of this browser's remember cookie, or "".
func (g *guard[U]) rememberToken(ctx context.Context, user U) string {
	g.mu.Lock()
	token := g.token
	g.mu.Unlock()
	if token != "" {
		return token
	}
	r, ok := g.sent(ctx)
	if ok && r.Expires > core.Now(ctx).Unix() && r.ID == user.AuthIdentifier() && equal(r.Token, user.AuthRememberToken()) {
		return r.Token
	}
	return ""
}

// fingerprint ties a session or a remember cookie to the password and the authenticator it
// was opened with. The stored hash has a random salt, so its SHA-256 says nothing about the
// password.
func fingerprint(user Authenticatable) string {
	return hashToken(user.AuthPassword() + twoFactorIdentity(user))
}

func hashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

func equal(a, b string) bool { return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1 }

func newToken() string { return rand.Text() + rand.Text() }
