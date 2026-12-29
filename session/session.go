// Package session keeps data between the HTTP requests of one browser: who is
// logged in, a theme, a message for the next page.
//
// Importing the package registers it as an origo module: New and Run configure it
// from the SESSION_* environment variables, fail at startup on a bad value, and add
// its HTTP middleware to the app. Commands then call the package functions with
// their ctx:
//
//	session.Put(ctx, "theme", "dark")
//	theme := session.ValueOr(ctx, "theme", "light")
//
// The cookie holds a random token and the driver holds the data, under the SHA-256
// of the token: memory (the default), file, or the drivers of
// origo/session/database and origo/session/redis. With the cookie driver the cookie
// holds the data itself, encrypted.
//
// # Saving
//
// A session starts with the first change: a request that stores nothing gets no
// cookie. It is loaded before the command and saved once, right before the response
// headers are sent. Put and the other functions that return no error need no check:
// when a change can't be saved, the response is a 500 problem+json instead of the
// command's. A change after the headers are sent, as from a stream command that
// already sent an item, is dropped and logged. Requests of one session that run at
// the same time do not wait for each other: the last write wins. With a server-side
// store, Regenerate replaces an ID only if no other request removed it first, so it
// does not undo a logout; SetUser and Invalidate always take effect. If creating the
// replacement fails, the old ID stays revoked. A logout that overlaps a Regenerate
// clears the cookie, but a session Regenerate created first stays in the store until
// it expires, and the browser keeps the cookie of whichever response arrives last.
// The cookie driver cannot revoke copies of a cookie before expiry; use a
// server-side store when logout must revoke stolen cookies (deploy:check warns about
// the cookie driver).
//
// # Logging in
//
// SetUser records who the session belongs to and changes its ID, so that a token
// planted before the login is worth nothing after it:
//
//	if err := session.SetUser(ctx, strconv.FormatInt(user.ID, 10)); err != nil {
//		return LoginOutput{}, fail.Internal(err)
//	}
//
// Invalidate logs out. A session also ends after Config.Lifetime without requests,
// and Config.AbsoluteLifetime after it started or after the last SetUser, on the
// app's clock (core.Now).
//
// # Cross-origin requests
//
// The package has no CSRF tokens. The cookie is SameSite=Lax, and an unsafe request
// (such as a POST) that a browser sends from another origin gets a 403 when it carries
// the session cookie. Without the cookie it runs, so an API called with a token works
// from any origin, but it has no session: it can't start one either, or another site
// could log its visitors in to an account of its own. Such a request finds no session,
// and SetUser returns ErrNoSession. A frontend on another origin that logs in with the
// session must be trusted:
//
//	protection := http.NewCrossOriginProtection()
//	if err := protection.AddTrustedOrigin("https://app.example.com"); err != nil { ... }
//	origo.Section[session.Config](cfg).CrossOrigin = protection
//
// Its scripts read the responses only if web.Config.CORS also lists that origin in
// AllowedOrigins, sets AllowCredentials and covers the paths it calls: by default CORS
// opens /api/ to every origin, but never with cookies. If the frontend is on another
// site, and not on a subdomain of the same one, the cookie needs SESSION_SAME_SITE=none.
//
// Set web.Config.CrossOrigin to check every request, whatever it carries. Then both
// checks apply: give them the same value to trust an origin.
//
// # Channels
//
// WebSocket commands read the session loaded at the handshake, as it was then, and
// can't change it: Regenerate, SetUser and Invalidate return ErrReadOnly. Before each
// call, and before a subscription is authorized, it is checked once: that it has not
// expired and, with a server-side store, that it was not removed or rotated since the
// handshake. That costs one store read per call. When the read fails, the call finds no
// session and those three return ErrNoSession; the next call checks again.
//
// Invalidate, SetUser and Regenerate also close the WebSocket connections opened with
// the session they end, and DestroyOtherSessions and DestroyUserSessions those of all the
// user's sessions, with code 1008, which stops their subscriptions and streams.
// Other instances are told through origo.Config.Broker. A session that expired, or that
// was removed from the store directly, as DestroyByUser of session/database does, is
// found within a minute; ws.CloseConnections closes at once by a key of your own, such
// as the user. With the cookie driver a connection opened later with a copy of the cookie
// lives until the session expires, and so does one whose instance missed the message.
//
// A handler of your own that hijacks the connection sees the handshake
// snapshot and is never rechecked, so it must close the connection itself. The other
// channels have no session: reads find nothing, changes are ignored, and those three
// return ErrNoSession.
package session

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/internal/drivers"
)

// Names of the built-in drivers.
const (
	Memory = "memory" // in the process: lost on restart, not shared by instances
	File   = "file"   // one file per session in the directory Config.URL
	Cookie = "cookie" // in the browser, encrypted with Config.Key
)

var (
	// ErrNoSession is returned when ctx has no session: the command runs on a
	// channel other than HTTP and WebSocket, or for a cross-origin request that
	// Config.CrossOrigin does not trust.
	ErrNoSession = errors.New("session: ctx has no session")
	// ErrReadOnly is returned for a change from a WebSocket command.
	ErrReadOnly = errors.New("session: the session of a WebSocket connection is read-only")
	// ErrCommitted is returned for a change after the response headers were sent.
	ErrCommitted = errors.New("session: the response headers are already sent")
	// ErrCookieTooLarge fails the response when the Cookie driver's cookie would
	// exceed what browsers store, 4096 bytes.
	ErrCookieTooLarge = errors.New("session: the data does not fit in a cookie: store less or use another driver")
)

// Record is a session as a Store keeps it.
type Record struct {
	// Payload is what Read returns: opaque bytes.
	Payload []byte
	// The other fields repeat or describe the payload, for stores that query them.
	UserID       string // of SetUser, or ""
	IP           string // of the last saved request
	UserAgent    string // of the last saved request, at most 512 bytes
	CreatedAt    time.Time
	LastActivity time.Time // now, on the app's clock
	ExpiresAt    time.Time // after LastActivity; the store may drop the record then
}

// Store keeps sessions. An id is 64 hexadecimal digits. Methods are safe for
// concurrent use and neither side modifies a payload after passing it on.
// sessiontest.Run checks an implementation.
type Store interface {
	// Read returns the payload of id and whether there is one. It may return an
	// expired one: the payload carries its own expiry.
	Read(ctx context.Context, id string) ([]byte, bool, error)
	// Create stores a new session.
	Create(ctx context.Context, id string, rec Record) error
	// Update replaces id only if it is still there, and reports whether it was, so
	// that a slow request can't bring back a session deleted meanwhile. The check
	// and the write are one step.
	Update(ctx context.Context, id string, rec Record) (bool, error)
	// Delete atomically removes id and reports whether it existed. A Regenerate
	// issues a replacement only when its own Delete removed the old ID.
	Delete(ctx context.Context, id string) (bool, error)
}

// UserSessions is implemented by a Store that can find the sessions of a user, for
// DestroyOtherSessions and DestroyUserSessions.
type UserSessions interface {
	// DestroyOthers deletes the sessions of Record.UserID userID, except the one with
	// the id except. An empty except spares none.
	DestroyOthers(ctx context.Context, userID, except string) error
}

// Driver opens the store of an app. Driver packages, such as origo/session/database,
// export one, which importing them adds to Config.Drivers.
type Driver struct {
	// Name is the SESSION_DRIVER value that selects the driver.
	Name string
	// Open returns the store at url without connecting. prefix is Config.Prefix. Its
	// error must not quote url. A Store that is also an io.Closer is closed with the app.
	Open func(url, prefix string) (Store, error)
	// Validate checks url without side effects, for env:check. Its error must not
	// quote url. It may be nil.
	Validate func(url string) error
}

// RegisterDriver adds d to the Config.Drivers of every app of the program, and returns d. A
// driver package calls it, so that importing the package is enough:
//
//	var Driver = session.RegisterDriver(session.Driver{...})
func RegisterDriver(d Driver) Driver {
	return drivers.Register(d, func(c *Config) *[]Driver { return &c.Drivers })
}

// Cipher encrypts sessions. Open fails for anything Seal did not return for the same
// additional data.
type Cipher interface {
	Seal(plaintext, additional []byte) ([]byte, error)
	Open(ciphertext, additional []byte) ([]byte, error)
}

// Config is the session module configuration. Override it in bootstrap with
// origo.Section[session.Config](cfg).
type Config struct {
	// Driver is where sessions are stored (SESSION_DRIVER): Memory, the default,
	// File, Cookie, or the name of one of Drivers.
	Driver string
	// Drivers are the drivers Driver may name besides the built-in ones.
	// Importing the package of one adds it. Append one of the app's own, which
	// replaces an imported one with its name.
	Drivers []Driver
	// URL is the address of the driver (SESSION_URL): the directory of File, the
	// table of origo/session/database, the server of origo/session/redis.
	URL string
	// Prefix keeps apps that share a server apart (SESSION_PREFIX). Only drivers
	// with one namespace for everything use it, such as origo/session/redis.
	Prefix string
	// Store replaces Driver with a store of your own. Whoever sets it closes it.
	Store Store

	// Lifetime is how long a session lives without requests (SESSION_LIFETIME), 2h
	// by default. A request extends it only once a twentieth has passed, to save
	// writes, so a session can end that much early.
	Lifetime time.Duration
	// AbsoluteLifetime ends a session that long after it started, or after the last
	// SetUser, whatever its activity (SESSION_ABSOLUTE_LIFETIME), 24h by default. A
	// negative value disables it.
	AbsoluteLifetime time.Duration
	// ExpireOnClose makes the browser drop the cookie when it closes
	// (SESSION_EXPIRE_ON_CLOSE). The lifetimes still apply.
	ExpireOnClose bool
	// SaveUninitialized starts a session on every request without one, even when
	// the command stores nothing.
	SaveUninitialized bool

	// Encrypt encrypts the data in the store (SESSION_ENCRYPT). Cookie always does.
	// Turning it on or off ends the sessions stored before.
	Encrypt bool
	// Key is a base64-encoded 32-byte AES-256-GCM key (SESSION_KEY).
	Key string
	// PreviousKeys still decrypt (SESSION_PREVIOUS_KEYS, comma-separated), so that
	// Key can be replaced without ending the sessions.
	PreviousKeys []string
	// Cipher replaces Key and PreviousKeys with encryption of your own.
	Cipher Cipher

	// CookieName is the name of the cookie (SESSION_COOKIE).
	CookieName string
	// Path and Domain limit where the browser sends it (SESSION_PATH, SESSION_DOMAIN).
	Path, Domain string
	// Secure sends it over HTTPS only (SESSION_SECURE_COOKIE), true by default.
	// Browsers make an exception for http://localhost, except Safari.
	Secure bool
	// HTTPOnly hides it from scripts (SESSION_HTTP_ONLY), true by default.
	HTTPOnly bool
	// SameSite is lax, the default, strict or none (SESSION_SAME_SITE).
	SameSite string
	// Partitioned keeps one cookie per top-level site (SESSION_PARTITIONED_COOKIE).
	Partitioned bool

	// CrossOrigin decides which unsafe cross-origin requests may use a session. One
	// it refuses gets its deny handler's response if it carries the session cookie,
	// and otherwise runs without a session. Nil trusts no other origin; set it to
	// trust some.
	CrossOrigin *http.CrossOriginProtection
}

var module = origo.Register(origo.Module[Config, *state]{
	Name: "session",
	Default: Config{
		Driver:           Memory,
		Lifetime:         2 * time.Hour,
		AbsoluteLifetime: 24 * time.Hour,
		CookieName:       "origo_session",
		Path:             "/",
		Secure:           true,
		HTTPOnly:         true,
		SameSite:         "lax",
	},
	Env: func(c *Config, env *origo.Env) {
		c.Driver = env.String("DRIVER", c.Driver)
		c.URL = env.String("URL", c.URL)
		c.Prefix = env.String("PREFIX", c.Prefix)
		c.Lifetime = env.Duration("LIFETIME", c.Lifetime)
		c.AbsoluteLifetime = env.Duration("ABSOLUTE_LIFETIME", c.AbsoluteLifetime)
		c.ExpireOnClose = env.Bool("EXPIRE_ON_CLOSE", c.ExpireOnClose)
		c.Encrypt = env.Bool("ENCRYPT", c.Encrypt)
		c.Key = env.String("KEY", c.Key)
		if keys := env.List("PREVIOUS_KEYS"); keys != nil {
			c.PreviousKeys = keys
		}
		c.CookieName = env.String("COOKIE", c.CookieName)
		c.Path = env.String("PATH", c.Path)
		c.Domain = env.String("DOMAIN", c.Domain)
		c.Secure = env.Bool("SECURE_COOKIE", c.Secure)
		c.HTTPOnly = env.Bool("HTTP_ONLY", c.HTTPOnly)
		c.SameSite = env.String("SAME_SITE", c.SameSite)
		c.Partitioned = env.Bool("PARTITIONED_COOKIE", c.Partitioned)
	},
	Validate:   validate,
	Start:      start,
	Stop:       stop,
	Middleware: func(st *state) func(http.Handler) http.Handler { return st.middleware },
	Deploy:     deploy,
	Describe:   func(st *state) string { return st.about },
})

// state is the module's state in one app.
type state struct {
	cfg    Config
	store  Store // nil: the cookie holds the data
	closer io.Closer
	cipher Cipher // nil: the store holds plain data
	about  string
}

var sameSites = map[string]http.SameSite{
	"lax": http.SameSiteLaxMode, "strict": http.SameSiteStrictMode, "none": http.SameSiteNoneMode,
}

func (c *Config) cookieDriver() bool { return c.Store == nil && c.Driver == Cookie }

// driver returns the one of Drivers that c selects, nil for a built-in one or Store.
func (c *Config) driver() (*Driver, error) {
	if c.Store != nil {
		return nil, nil
	}
	switch c.Driver {
	case Memory, Cookie:
		return nil, nil
	case File:
		if c.URL == "" {
			return nil, errors.New("SESSION_DRIVER is file but SESSION_URL does not name its directory")
		}
		return nil, nil
	}
	names := "memory, file, cookie"
	for i, d := range c.Drivers {
		if d.Name == c.Driver {
			return &c.Drivers[i], nil
		}
		names += ", " + d.Name
	}
	return nil, fmt.Errorf("SESSION_DRIVER is unknown: use one of %s, or %s", names, drivers.Import("session", c.Driver, "redis", "database"))
}

func (c *Config) newCipher() (Cipher, error) {
	switch {
	case !c.Encrypt && !c.cookieDriver():
		return nil, nil
	case c.Cipher != nil:
		return c.Cipher, nil
	}
	return newKeyring(c.Key, c.PreviousKeys)
}

func validate(c Config) error {
	var errs []error
	d, err := c.driver()
	if err == nil && d != nil && d.Validate != nil {
		if err = d.Validate(c.URL); err != nil {
			err = fmt.Errorf("SESSION_URL: %w", err)
		}
	}
	errs = append(errs, err)
	if c.Lifetime < time.Second {
		errs = append(errs, errors.New("SESSION_LIFETIME must be at least 1s"))
	}
	if c.AbsoluteLifetime >= 0 && c.AbsoluteLifetime < time.Second {
		errs = append(errs, errors.New("SESSION_ABSOLUTE_LIFETIME must be at least 1s, or negative, such as -1s, to disable it"))
	}
	_, err = c.newCipher()
	errs = append(errs, err)
	if _, ok := sameSites[c.SameSite]; !ok {
		errs = append(errs, errors.New("SESSION_SAME_SITE must be lax, strict or none"))
	}
	if !c.Secure && (c.SameSite == "none" || c.Partitioned) {
		errs = append(errs, errors.New("SESSION_SAME_SITE=none and SESSION_PARTITIONED_COOKIE need SESSION_SECURE_COOKIE: browsers refuse the cookie without it"))
	} else if c.cookie("").Valid() != nil {
		errs = append(errs, errors.New("SESSION_COOKIE, SESSION_PATH and SESSION_DOMAIN must make a valid cookie"))
	}
	return errors.Join(errs...)
}

func start(c Config) (*state, error) {
	if c.CrossOrigin == nil {
		c.CrossOrigin = http.NewCrossOriginProtection()
		c.CrossOrigin.SetDenyHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			writeProblem(w, r, http.StatusForbidden, crossOriginProblem)
		}))
	}
	st := &state{cfg: c, store: c.Store, about: c.Driver}
	var err error
	if st.cipher, err = c.newCipher(); err != nil {
		return nil, err
	}
	d, err := c.driver()
	switch {
	case err != nil:
		return nil, err
	case c.Store != nil:
		st.about = "custom store"
	case d != nil:
		if st.store, err = d.Open(c.URL, c.Prefix); err != nil {
			return nil, fmt.Errorf("SESSION_URL: %w", err)
		}
		st.closer, _ = st.store.(io.Closer)
	case c.Driver == Memory:
		st.store = &memoryStore{records: map[string]Record{}}
	case c.Driver == File:
		st.store = &fileStore{dir: c.URL}
	}
	return st, nil
}

func stop(_ context.Context, st *state) error {
	if st.closer == nil {
		return nil
	}
	return st.closer.Close()
}

func deploy(c Config) []string {
	var warns []string
	if c.Store == nil && c.Driver == Memory {
		warns = append(warns, "SESSION_DRIVER is memory: a restart logs everyone out and instances do not share sessions")
	}
	if c.Store == nil && c.Driver == Cookie {
		warns = append(warns, "SESSION_DRIVER is cookie: a copied session cookie stays valid until it expires, even after logout; use a server-side store when logout must revoke copies")
	}
	if !c.Secure {
		warns = append(warns, "SESSION_SECURE_COOKIE is false: the session cookie also travels over plain HTTP")
	}
	if !c.HTTPOnly {
		warns = append(warns, "SESSION_HTTP_ONLY is false: scripts of the page can read the session cookie")
	}
	if c.SameSite == "none" {
		warns = append(warns, "SESSION_SAME_SITE is none: requests from other sites carry the session, so session.Config.CrossOrigin must trust only origins of yours")
	}
	return warns
}

// cookie returns the session cookie holding value, without an expiry.
func (c *Config) cookie(value string) *http.Cookie {
	return &http.Cookie{ //nolint:gosec // G124: the attributes are Config's, checked by validate
		Name: c.CookieName, Value: value, Path: c.Path, Domain: c.Domain,
		Secure: c.Secure, HttpOnly: c.HTTPOnly, SameSite: sameSites[c.SameSite], Partitioned: c.Partitioned,
	}
}

// Cookie returns an empty cookie called name with the attributes of the session
// cookie. origo/auth reaches it through channel.BrowserSessionKey, for its remember
// cookie.
func (s *session) Cookie(name string) *http.Cookie {
	c := s.st.cfg.cookie("") //nolint:gosec // G124: the attributes are Config's, checked by validate
	c.Name = name
	return c
}

// The methods below are for origo/auth too, which looks at the session of every request.

// Sent reports whether the request brought a session cookie, even one that opens nothing.
func (s *session) Sent() bool { return s.sent }

// Peek returns the user and the JSON under key. Unlike UserID and Value it does not count
// as a use of the session, which would end its flash data.
func (s *session) Peek(key string) (user string, raw []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.user, s.data[key]
}

// Vary says that the response depends on the cookies of the request.
func (s *session) Vary() { s.varies.Store(true) }

// Drop ends the session as another request would have: its record goes and the rest of
// this request has an empty one, but the browser keeps its cookie. Clearing that, as
// Invalidate does, could undo the new cookie that the other request sent meanwhile.
func (s *session) Drop() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.locked != nil {
		return s.locked
	}
	s.renew()
	s.clear()
	s.created, s.loaded = time.Time{}, false
	return nil
}

// Ignore leaves the session and its cookie as they are at the end of the request, which
// does not even count as activity: another credential authenticates it.
func (s *session) Ignore() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ignored = true
}

// tokenLen is the length of a token: 32 random bytes in base64.
const tokenLen = 43

func newToken() string {
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

// hashToken returns the ID of the session that token opens. Stores see only the ID,
// so reading one gives nobody a working cookie.
func hashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}
