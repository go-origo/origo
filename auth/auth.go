// Package auth logs users in, protects commands and authorizes what users do. It
// follows the auth package of Laravel for Go.
//
// The app embeds Auth with its user model:
//
//	type App struct {
//		core.Core[App]
//		auth.Auth[App, models.User]
//	}
//
// Commands take the user as an input, which only this package can fill:
//
//	User models.User  `ext:"auth"` // a login is required: guests get Unauthenticated
//	User *models.User `ext:"auth"` // nil for a guest
//
// A command that needs a login but not the user goes behind WithAuth, and one that
// anybody may call behind Public. The app does not start when a command that clients
// reach has none of these. RequirePassword is WithAuth for sensitive actions: the user has to
// confirm the password first, with ConfirmPassword.
//
// Attempt and Login log a user in with the session of origo/session, and Logout logs
// them out. Policies are plain functions: see Ability.
//
// Scripts, mobile apps and other servers use personal access tokens instead, which
// AUTH_TOKENS=true or Config.Tokens turns on, with CreateTokensTable as a migration. A user
// makes one with CreateToken, behind RequirePassword, and RequireScopes limits what it may
// call:
//
//	secure := a.RequirePassword().Branch()
//	secure.HTTP("POST /tokens").Command(tokens.Create)
//	secure.HTTP("GET /tokens").Command(tokens.List)
//	secure.HTTP("DELETE /tokens/{id}").Command(tokens.Revoke)
//	a.RequireScopes("orders:read").HTTP("GET /orders").Command(orders.List)
//
// As in Laravel for Go, CreateToken without options makes a token that has every scope and
// never expires, so pass WithScopes and ExpiresIn. And a command without RequireScopes takes
// every token, whatever its scopes, even one with none: WithAuth and ext:"auth" only ask for a
// user. So name a scope on whatever a limited token must not reach, above all on what changes
// the user's email, password or other ways into the account. A branch does it for many
// commands, which then refuse a token with neither that scope nor "*":
//
//	account := a.RequireScopes("account").Branch()
//	account.HTTP("PUT /email").Command(accounts.ChangeEmail)
//
// Keep the commands that make, list and revoke tokens behind RequirePassword, which no caller
// with a token passes. A token may still end itself: see CurrentToken.
//
// The client sends "Authorization: Bearer <token>" on HTTP, MCP and gRPC, and with the
// handshake of a WebSocket connection. With tokens on, a request with an Authorization
// header, of any scheme, has no session and does not use the remember cookie: a token that is
// wrong, revoked or expired makes a guest, so WithAuth answers 401, and never the user of the
// session, as on the API routes of Laravel for Go. So a client leaves the header out where it
// uses the session, as in a login or a registration, whose Attempt or Login otherwise fails
// with 400.
//
// A proxy that asks for HTTP Basic credentials, such as one in front of a staging server, makes
// browsers send that header with every request. Have the proxy remove it, or a middleware in
// web.Config.Middleware, which runs first; otherwise nobody can log in.
//
// On gRPC a Public command has to take the user to see that of a token. The CLI takes no
// tokens, since other users of the machine see the arguments of a program. For another kind
// of credential set Config.Guard with Via.
//
// SendResetLinkWith and ResetPassword are for a user who forgot the password. The app
// delivers the token, and a migration creates the table with
// CreatePasswordResetTokensTable.
//
// SendVerificationLinkWith and VerifyEmail verify a user's email address with time-limited
// tokens encrypted with HASH_KEY, and RequireVerifiedEmail guards commands that require a
// verified address. The app delivers the token and the user model implements MustVerifyEmail.
//
// Two-factor authentication, with an authenticator app and recovery codes, needs a column and
// two methods on the user model: see TwoFactorAuthenticatable, and EnableTwoFactor for the
// commands. Attempt then returns ErrTwoFactorRequired for a user who turned it on, and
// CompleteTwoFactorChallenge finishes the login. A command that hands out tokens has to call
// VerifyTwoFactor itself.
//
// WebSocket commands see the user of the session, and can't log anybody in or out. A
// login or logout closes the connections opened with the session it ends, and
// UpdatePassword, LogoutOtherDevices, ResetPassword, ConfirmTwoFactor and DisableTwoFactor
// those of all the user's sessions, this one's included.
// origo.Config.Broker tells the other instances, which otherwise find out within a minute,
// except of a logout with the cookie driver. Revoking a token closes the connections opened
// with it in the same way. Connections of a Config.Guard credential need keys of their own:
// see ws.Config.ConnectionKeys.
package auth

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/channel"
	"github.com/go-origo/origo/session"
)

// Config is optional: by default users log in with their email and the session. Change
// it in bootstrap with origo.Section[auth.Config](cfg).
type Config struct {
	// Username is the column users log in with, and the field Attempt reports its
	// errors on: "email" by default.
	Username string
	// RememberFor is how long the remember cookie lasts: 400 days by default, the
	// longest browsers allow.
	RememberFor time.Duration
	// Users finds and updates the users: a Users of the app's user model. By default
	// it is ModelUsers.
	Users any
	// Guard authenticates each request from its own credentials: see Via. By default
	// only the session does.
	Guard requestGuard
	// Tokens accepts the personal access tokens of CreateToken: AUTH_TOKENS. They come
	// before Guard and the session, which serve only requests without an Authorization
	// header then: a login must not carry one, also not for HTTP Basic. Behind a proxy that
	// asks for Basic credentials, remove the header before it gets here.
	Tokens bool
	// TokenPrefix starts new tokens, such as "acme_", so that secret scanners know them:
	// AUTH_TOKEN_PREFIX. It may have ASCII letters, digits and -._~+/, and changing it does
	// not end the tokens issued before.
	TokenPrefix string
	// PasswordReset configures SendResetLinkWith and ResetPassword.
	PasswordReset PasswordResetConfig
	// EmailVerification configures SendVerificationLinkWith and VerifyEmail.
	EmailVerification EmailVerificationConfig
}

const (
	defaultRememberFor = 400 * 24 * time.Hour
	// checkTimeout bounds the lookup of the user of an open connection: its ctx has no
	// deadline, so a stuck database would end the checks. A failed one is tried again.
	checkTimeout = 5 * time.Second
)

type state struct {
	cfg Config
	// Set by Setup.
	users    any                                                    // Users[U]
	loggedIn func(context.Context) (bool, error)                    // whether the session of ctx still logs its user in
	accepts  func(ctx context.Context, bearer string) (bool, error) // whether bearer is a valid token
	scopes   []string                                               // all that RequireScopes and RequireAnyScope name
}

var module = origo.Register(origo.Module[Config, *state]{
	Name:    "auth",
	Default: Config{Username: "email"},
	Env: func(c *Config, env *origo.Env) {
		c.Tokens = env.Bool("TOKENS", c.Tokens)
		c.TokenPrefix = env.String("TOKEN_PREFIX", c.TokenPrefix)
	},
	Validate: func(c Config) error {
		var tokens error
		if c.Tokens && strings.ContainsFunc(c.TokenPrefix, func(r rune) bool {
			return !strings.ContainsRune(base62, r) && !strings.ContainsRune("-._~+/", r)
		}) {
			tokens = errors.New("TokenPrefix may have only ASCII letters, digits and -._~+/")
		}
		return errors.Join(tokens, c.PasswordReset.validate(), c.EmailVerification.validate())
	},
	Start: func(c Config) (*state, error) {
		if c.Username == "" {
			c.Username = "email"
		}
		if c.RememberFor <= 0 {
			c.RememberFor = defaultRememberFor
		}
		c.RememberFor = max(c.RememberFor, time.Second)
		c.PasswordReset = c.PasswordReset.withDefaults()
		c.EmailVerification = c.EmailVerification.withDefaults()
		return &state{cfg: c}, nil
	},
	Middleware: func(st *state) func(http.Handler) http.Handler { return st.withVisit },
})

// visit is what a login needs of the HTTP request.
type visit struct {
	sent    string  // the remember cookie the browser sent
	header  *string // the Authorization header, in an app with tokens
	mu      sync.Mutex
	w       http.ResponseWriter
	session browserSession // or nil
}

// browserSession is what origo/session offers under channel.BrowserSessionKey.
type browserSession interface {
	Cookie(name string) *http.Cookie // the attributes of the session cookie
	Sent() bool
	Peek(key string) (user string, raw []byte)
	Vary()
	Drop() error
	Ignore()
}

type visitKey struct{}

// withVisit runs inside the middleware of origo/session.
func (st *state) withVisit(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		v := &visit{w: w}
		ctx := context.WithValue(r.Context(), visitKey{}, v)
		s, _ := ctx.Value(channel.BrowserSessionKey{}).(browserSession)
		if values := r.Header["Authorization"]; st.cfg.Tokens && len(values) > 0 {
			v.header = new(strings.Join(values, ", ")) // two of them are no token
			if s != nil {
				s.Ignore()
			}
			ctx = st.watchToken(hideSession(ctx), *v.header)
		} else {
			v.session = s
			if c, err := r.Cookie(rememberCookie); err == nil {
				v.sent = c.Value
			}
			ctx = st.watchLogin(ctx)
		}
		inner := r.WithContext(ctx)
		// The router sets Pattern, for outer middleware to log; net/http removes the
		// temporary files of MultipartForm only from the request it made.
		defer func() { r.Pattern, r.MultipartForm = inner.Pattern, inner.MultipartForm }()
		next.ServeHTTP(w, inner)
	})
}

// hideSession takes the session of the cookie out of ctx, which may be another user's than
// the token, and stops the calls of a WebSocket connection from checking it.
func hideSession(ctx context.Context) context.Context {
	ctx = context.WithValue(ctx, channel.BrowserSessionKey{}, struct{}{})
	return context.WithValue(ctx, channel.CallContextKey{}, struct{}{})
}

// watchLogin makes the check that closes a WebSocket connection when its session ends
// also close it when the session no longer logs its user in: after a password change, a
// store that can't find the sessions of a user keeps them, and an instance can miss the
// message that closes their connections.
func (st *state) watchLogin(ctx context.Context) context.Context {
	conn, ok := ctx.Value(channel.ConnectionSessionKey{}).(channel.ConnectionSession)
	if !ok || conn.User == "" || st.loggedIn == nil {
		return ctx
	}
	conn.Check = checkLogin(conn.Check, st.loggedIn)
	return context.WithValue(ctx, channel.ConnectionSessionKey{}, conn)
}

// watchToken is watchLogin for a connection opened with an Authorization header. Revoke
// closes it by the ID of its token.
func (st *state) watchToken(ctx context.Context, header string) context.Context {
	var conn channel.ConnectionSession // hides the one of the cookie
	bearer := credential(header)
	if id, _ := parseToken(bearer); id != 0 && st.accepts != nil {
		conn.ID = tokenSession(id)
		conn.Check = checkLogin(
			func(ctx context.Context) (context.Context, bool, error) { return ctx, true, nil },
			func(ctx context.Context) (bool, error) { return st.accepts(ctx, bearer) })
	}
	return context.WithValue(ctx, channel.ConnectionSessionKey{}, conn)
}

// checkLogin returns the check of a connection that closes when holds or loggedIn say so.
func checkLogin(holds func(context.Context) (context.Context, bool, error), loggedIn func(context.Context) (bool, error)) func(context.Context) (context.Context, bool, error) {
	first, guest := true, false
	return func(ctx context.Context) (context.Context, bool, error) { // never concurrently
		// Also when it fails: a login that ended until the next check must not look like a
		// guest's. At worst that closes a guest's connection once.
		opening := first
		first = false
		ctx, ok, err := holds(ctx)
		if !ok || err != nil || guest {
			return ctx, ok, err
		}
		lookup, cancel := context.WithTimeout(ctx, checkTimeout)
		defer cancel()
		if ok, err = loggedIn(lookup); err == nil && opening {
			// Opened with a login that had ended already: a guest's, as on HTTP.
			guest = !ok
		}
		return ctx, ok || guest, err
	}
}

// remember sets the remember cookie of the response, or removes it from the browser
// for a negative maxAge.
func (v *visit) remember(value string, maxAge int) {
	v.mu.Lock()
	defer v.mu.Unlock()
	c := v.session.Cookie(rememberCookie) //nolint:gosec // G124: the attributes are those of the session cookie
	c.Value, c.MaxAge, c.HttpOnly = value, maxAge, true
	v.session.Vary() // a shared cache must not hand the cookie to others
	h := v.w.Header()
	h["Set-Cookie"] = slices.DeleteFunc(h["Set-Cookie"], func(s string) bool { return strings.HasPrefix(s, rememberCookie+"=") })
	http.SetCookie(v.w, c)
}

// Auth is the extension an App embeds, once, with its user model U. Embed it before the
// extensions whose own hooks use the user: hooks run in the order of the fields.
type Auth[S any, U Authenticatable] struct{ core.Ext[S] }

type publicKey struct{}

type verifiedKey struct{}

type signedIn[U any] struct {
	User U `ext:"auth"`
}

type maybeSignedIn[U any] struct {
	User *U `ext:"auth"`
}

// WithAuth lets only logged-in users through; guests get Unauthenticated. A command
// that takes the user with ext:"auth" does not need it.
func (a *Auth[S, U]) WithAuth() *S {
	return a.With(func(ctx context.Context, _ signedIn[U], next core.Next) core.NoErrors {
		err := next(ctx)
		return err
	})
}

// RequireVerifiedEmail lets only logged-in users whose email address is verified through; guests
// get Unauthenticated and unverified users get EmailUnverified. The app's user model must
// implement MustVerifyEmail, or Build fails.
func (a *Auth[S, U]) RequireVerifiedEmail() *S {
	if !reflect.TypeFor[U]().Implements(reflect.TypeFor[MustVerifyEmail]()) {
		return a.Set(verifiedKey{}, true)
	}
	return a.With(func(ctx context.Context, in signedIn[U], next core.Next) core.Err[EmailUnverified] {
		if !any(in.User).(MustVerifyEmail).HasVerifiedEmail() {
			return EmailUnverified{}
		}
		err := next(ctx)
		return err
	})
}

// Public declares that anybody may call a command.
func (a *Auth[S, U]) Public() *S { return a.Set(publicKey{}, true) }

// Setup implements the core extension hook.
func (a *Auth[S, U]) Setup(app *core.App) error {
	st, err := module.Of(app)
	if err != nil {
		return err
	}
	users, ok := st.cfg.Users.(Users[U])
	switch {
	case st.cfg.Users == nil:
		users = ModelUsers[U]{Username: st.cfg.Username}
	case !ok:
		return fmt.Errorf("auth.Config.Users is a %T, which is not an auth.Users[%v]", st.cfg.Users, reflect.TypeFor[U]())
	}
	st.users = users
	st.loggedIn = func(ctx context.Context) (bool, error) {
		print, ours := session.Value[string](ctx, fingerprintKey)
		if !ours { // the app itself called session.SetUser
			return true, nil
		}
		user, err := Found(users.Find(ctx, session.UserID(ctx)))
		return user != nil && equal(print, fingerprint(*user)), err
	}
	st.accepts = func(ctx context.Context, bearer string) (bool, error) {
		token, _, err := findBearer(ctx, users, bearer)
		return token != nil, err
	}

	var via RequestGuard[U]
	if st.cfg.Guard != nil {
		if via, ok = st.cfg.Guard.(RequestGuard[U]); !ok {
			return fmt.Errorf("auth.Config.Guard is a %T, but App embeds auth.Auth[App, %v]", st.cfg.Guard, reflect.TypeFor[U]())
		}
	}
	if err := via.install(app, st.cfg.Tokens); err != nil {
		return err
	}
	fromSession := st.cfg.Guard == nil || via.session
	// The user is known before any middleware or listener asks who it is.
	core.BeforeResolving[*U](channel.Key{}, app, "auth", func(ctx context.Context, resolve func(context.Context) (bool, error)) (context.Context, error) {
		ctx, b := open(ctx, st, users, fromSession)
		used, err := resolve(ctx)
		if !used && b.load != nil {
			err = b.load(ctx)
		}
		return ctx, err
	})
	app.Resolver("auth", func(ctx context.Context, in requestGuards[U]) (*U, core.NoErrors) {
		user, err := in.user(ctx, users)
		return user, err
	})
	app.Resolver("auth", func(ctx context.Context, in maybeSignedIn[U]) (U, core.Err[Unauthenticated]) {
		if in.User == nil {
			var none U
			challengeGuest(ctx)
			return none, Unauthenticated{}
		}
		return *in.User, nil
	})
	app.OnBuild(checkDeclared[U])
	if st.cfg.Tokens {
		describe[U](app)
	}
	st.registerCommands(app)
	var errs []error
	for _, check := range setupChecks {
		errs = append(errs, check(app))
	}
	// Last: without the resolvers every command that takes the user would report an error too.
	return errors.Join(append(errs, checkTwoFactor(app, users))...)
}

var setupChecks []func(app *core.App) error

// CheckAtSetup makes every app with Auth run check when it starts, and fail with its error,
// for a package of origo that adds logins, such as origo/auth/passkeys. Call it from init.
func CheckAtSetup(_ channel.Key, check func(app *core.App) error) {
	setupChecks = append(setupChecks, check)
}

// checkDeclared refuses a command that clients reach and that does not say who may
// call it.
func checkDeclared[U any](cmd *core.Info) error {
	user := reflect.TypeFor[U]()
	if _, needVerified := cmd.Value(verifiedKey{}); needVerified && !user.Implements(reflect.TypeFor[MustVerifyEmail]()) {
		return fmt.Errorf("auth: RequireVerifiedEmail needs %v to implement auth.MustVerifyEmail", user)
	}
	if _, public := cmd.Value(publicKey{}); public || cmd.UsesExt("auth", user) || takes(cmd.In, reflect.PointerTo(user)) {
		return nil
	}
	var open []string
	for _, ch := range []string{"http", "ws", "mcp", "grpc"} {
		if _, ok := cmd.For(ch); ok {
			open = append(open, ch)
		}
	}
	if len(open) == 0 {
		return nil
	}
	return fmt.Errorf("auth: clients reach this command on %s: take the user with ext:\"auth\", or add WithAuth, RequirePassword, RequireScopes or Public", strings.Join(open, ", "))
}

// takes reports whether a command takes user in its own input. A *U that only middleware
// or a resolver takes says nothing about who may call the command, while a U anywhere
// refuses guests.
func takes(in, user reflect.Type) bool {
	if in.Kind() != reflect.Struct {
		return false
	}
	for f := range in.Fields() {
		if f.Type == user && f.Tag.Get("ext") == "auth" || f.Anonymous && takes(f.Type, user) {
			return true
		}
	}
	return false
}

type boxKey struct{}

// box holds the guard of a call. The hook on every command puts it in ctx and, where the
// command uses the user, runs the ext:"auth" resolver, which fills it, so that middleware,
// nested Calls, listeners and policies see the same user.
type box struct {
	mu   sync.Mutex
	g    current
	done bool                        // the request guards ran
	load func(context.Context) error // finds the user of the session, or nil; set by open only
}

func (b *box) get() (g current, done bool) {
	if b == nil {
		return nil, false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.g, b.done
}

func find(ctx context.Context) current {
	b, _ := ctx.Value(boxKey{}).(*box)
	g, _ := b.get()
	return g
}

// open gives a call its box. A nested Call sees the user of its caller; a call from a
// channel never does, unless WithUser made it.
func open[U Authenticatable](ctx context.Context, st *state, users Users[U], fromSession bool) (context.Context, *box) {
	ch := core.Current(ctx).Channel
	from, _ := ctx.Value(boxKey{}).(*box)
	outer, done := from.get()
	if outer != nil && ch == "" {
		if done {
			return ctx, &box{}
		}
		// The caller did not run its request guards: it is Public. A credential given to
		// this Call counts for this Call only.
		b := &box{g: outer}
		return context.WithValue(ctx, boxKey{}, b), b
	}
	b := &box{}
	ctx = context.WithValue(ctx, boxKey{}, b)
	acting, _ := outer.(*guard[U])
	if acting != nil && !acting.acting {
		acting = nil
	}
	v, _ := ctx.Value(visitKey{}).(*visit)
	if acting == nil && v != nil && v.header != nil {
		g := tokenGuard(ctx, users)
		b.g, b.load = g, func(ctx context.Context) error { return g.authenticate(ctx, *v.header) }
		return ctx, b
	}
	if !fromSession || ch != "http" && ch != "ws" {
		if acting != nil {
			b.g = acting
		}
		return ctx, b
	}
	g := &guard[U]{st: st, users: users, visit: v}
	switch {
	case ch == "ws":
		g.noSession = session.ErrReadOnly
	case !session.HasSession(ctx) || g.visit == nil || g.visit.session == nil:
		g.noSession = session.ErrNoSession
	}
	b.g = g
	if acting != nil {
		g.acting, g.user = true, acting.user
		return ctx, b
	}
	b.load = g.load
	return ctx, b
}

func currentOf(ctx context.Context) current {
	g := find(ctx)
	if g == nil {
		panic("auth: this ctx has no authentication: take the user with ext:\"auth\" or add WithAuth; a cron job, a CLI command and a script have no logged-in user, so pass one with auth.WithUser(ctx, &user)")
	}
	return g
}

// sessionOf returns the guard for a function that needs the session.
func sessionOf(ctx context.Context, operation string) (current, error) {
	g := find(ctx)
	if g == nil {
		return nil, needsSession(operation, session.ErrNoSession)
	}
	return g, g.requireSession(operation)
}

func needsSession(operation string, why error) error {
	return fmt.Errorf("auth: %s needs a session that can be changed: %w", operation, why)
}

func usersOf[U Authenticatable](ctx context.Context) (Users[U], error) {
	st, err := module.From(ctx)
	if err != nil {
		return nil, err
	}
	users, ok := st.users.(Users[U])
	if !ok {
		return nil, fmt.Errorf("auth: embed auth.Auth[App, %v] in the App type", reflect.TypeFor[U]())
	}
	return users, nil
}

// Unauthenticated is returned when a guest calls what needs a login.
type Unauthenticated struct {
	core.Unauthenticated[Unauthenticated] `message:"Unauthenticated."`
}

// EmailUnverified is returned by RequireVerifiedEmail when the logged-in user has not verified
// their email address.
type EmailUnverified struct {
	core.Forbidden[EmailUnverified] `message:"Your email address is not verified."`
}

var errOtherUser = errors.New("auth: this app logs in users of another type")

// User returns a copy of the logged-in user, or nil for a guest. In a command prefer
// an input with ext:"auth", which the build checks; User is for the code below it and
// for listeners. It panics where nothing authenticates the call: a cron job, a CLI
// command and a script have no logged-in user until WithUser gives them one.
func User[U Authenticatable](ctx context.Context) *U {
	g, ok := currentOf(ctx).(*guard[U])
	if !ok {
		panic(errOtherUser)
	}
	return g.currentUser()
}

// Check reports whether a user is logged in. It panics where User does.
func Check(ctx context.Context) bool { return currentOf(ctx).userID() != "" }

// ID returns the ID of the logged-in user as text, or "" for a guest and where
// nothing authenticates the call.
func ID(ctx context.Context) string {
	if g := find(ctx); g != nil {
		return g.userID()
	}
	return ""
}

// Authenticated returns nil when a user is logged in, and Unauthenticated for a guest.
// A command that returns its error declares it. It panics where User does.
func Authenticated(ctx context.Context) error {
	if Check(ctx) {
		return nil
	}
	challengeGuest(ctx)
	return Unauthenticated{}
}

// ViaRemember reports whether the remember cookie logged the user in on this request.
// It panics where User does.
func ViaRemember(ctx context.Context) bool { return currentOf(ctx).viaRemember() }

// WithUser returns a ctx in which user is logged in, or nobody for nil, without a
// session and without running a request guard: for jobs, CLI commands and tests.
func WithUser[U Authenticatable](ctx context.Context, user *U) context.Context {
	return context.WithValue(ctx, boxKey{}, &box{g: &guard[U]{user: user, acting: true, noSession: session.ErrNoSession}})
}
