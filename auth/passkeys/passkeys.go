// Package passkeys logs users in with a passkey: the fingerprint, the face or the PIN of
// their device, or a security key. The names and the behaviour follow the PHP package
// laravel/passkeys; Laravel for Go has no such package. The device does the work, so it
// needs no service and no account, and browsers allow it on http://localhost.
//
// The app embeds auth.Auth as usual and adds the table to its migrations:
//
//	{Name: "2026_12_28_100000_create_passkeys_table", Run: passkeys.CreateTable},
//
// Both steps of the browser get a command. The first returns the options for
// navigator.credentials, the second takes the credential that comes back:
//
//	func LoginOptions(ctx context.Context, _ core.NoInput) (passkeys.Options, core.NoErrors) {
//		options, err := passkeys.LoginOptions(ctx)
//		return options, err
//	}
//
//	type LoginInput struct {
//		Credential passkeys.Credential `json:"credential" validate:"required"`
//		Remember   bool                `json:"remember,omitzero"`
//	}
//
//	func Login(ctx context.Context, in LoginInput) (models.User, core.NoErrors) {
//		user, err := passkeys.Verify[models.User](ctx, in.Credential)
//		if err != nil {
//			return models.User{}, err
//		}
//		err = auth.Login(ctx, user, in.Remember)
//		return *user, err
//	}
//
// RegisterOptions and Register add a passkey to the logged-in user in the same way, and
// ConfirmOptions and Confirm let one stand in for the password of auth.Auth.RequirePassword:
//
//	type RegisterInput struct {
//		User       models.User         `ext:"auth"`
//		Name       string              `json:"name" validate:"required,max=255"`
//		Credential passkeys.Credential `json:"credential" validate:"required"`
//	}
//
//	func Register(ctx context.Context, in RegisterInput) (passkeys.Passkey, core.NoErrors) {
//		passkey, err := passkeys.Register(ctx, &in.User, in.Name, in.Credential)
//		return passkey, err
//	}
//
//	type ConfirmInput struct {
//		User       models.User         `ext:"auth"`
//		Credential passkeys.Credential `json:"credential" validate:"required"`
//		Remember   bool                `json:"remember,omitzero"` // unused, but @laravel/passkeys sends it
//	}
//
//	type Status struct {
//		Status string `json:"status"`
//	}
//
//	func Confirm(ctx context.Context, in ConfirmInput) (Status, core.NoErrors) {
//		err := passkeys.Confirm(ctx, &in.User, in.Credential)
//		return Status{"passkey-confirmed"}, err
//	}
//
// The routes are those of Laravel:
//
//	a.Public().HTTP("GET /passkeys/login/options").Command(account.LoginOptions)
//	a.Public().HTTP("POST /passkeys/login").Command(account.Login)
//	a.HTTP("GET /passkeys/confirm/options").Command(account.ConfirmOptions)
//	a.HTTP("POST /passkeys/confirm").Command(account.Confirm)
//	secure := a.RequirePassword().Branch()
//	secure.HTTP("GET /user/passkeys/options").Command(account.RegisterOptions)
//	secure.HTTP("POST /user/passkeys").Command(account.Register)
//	secure.HTTP("DELETE /user/passkeys/{id}").Command(account.Delete)
//
// # Frontend
//
// With these routes, Laravel's npm client @laravel/passkeys works with the API:
//
//	await Passkeys.register({ name: "Phone" });
//	await Passkeys.verify({ remember: true });
//	await Passkeys.verify({ routes: { options: "/passkeys/confirm/options", submit: "/passkeys/confirm" } });
//
// From another origin than the API it needs Passkeys.configure({ fetch: { credentials:
// "include" } }) and routes that are whole URLs.
//
// It sends remember with every verify, also to confirm, and an input without that field
// refuses it. It reads JSON from every answer, so the commands of the second step return an
// output, not core.NoOutput. Of an error it knows only the status, not the message, since it
// expects Laravel's format: choose the text by ServerError.status, such as 422 for a passkey
// that was refused and 429 for too many attempts.
//
// # Configuration
//
// Two variables are needed:
//
//	APP_FRONTEND_URL=https://app.example.com
//	HASH_KEY=the output of openssl rand -base64 32
//
// A passkey belongs to the host of APP_FRONTEND_URL, the relying party, and works only on
// pages of its origin. It is a permanent choice: passkeys made for one relying party never
// work for another. Before the first passkey, set PASSKEYS_RELYING_PARTY_ID to example.com to
// share them between app.example.com and other subdomains, and list the origin of each in
// PASSKEYS_ALLOWED_ORIGINS.
//
// A page in a frame of another origin can't use the passkeys, or that origin could trick the
// user into a login there. To allow it, list the page around in PASSKEYS_ALLOWED_TOP_ORIGINS.
// The allow attribute of the frame needs publickey-credentials-get too, and
// publickey-credentials-create to add a passkey. In a page of another site, browsers send the
// session only with SESSION_SAME_SITE=none, and those that block third-party cookies only with
// SESSION_PARTITIONED_COOKIE=true.
//
// Guests of one network share a limit of six calls per minute, which is three logins, or fewer
// with autofill, where each login page that opens takes a call. If many of your users share a
// network, such as an office, raise Config.GuestThrottle.
//
// Devices know a user by an ID made with HASH_KEY, or with PASSKEYS_USER_HANDLE_SECRET. The
// app does not start without either.
//
// The challenge between the two steps is in the session, which must reach the frontend's
// requests: they are sent with credentials, to an API on the same site, such as
// api.example.com for app.example.com. So the commands work on HTTP only.
package passkeys

import (
	"cmp"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/url"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/go-webauthn/webauthn/protocol"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/auth"
	"github.com/go-origo/origo/cache"
	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/hash"
	"github.com/go-origo/origo/internal/channel"
	"github.com/go-origo/origo/internal/dbmeta"
)

// Config is optional. Change it in bootstrap with origo.Section[passkeys.Config](cfg).
type Config struct {
	// RelyingPartyID is the domain the passkeys belong to: by default the host of
	// APP_FRONTEND_URL (PASSKEYS_RELYING_PARTY_ID). A change makes every passkey useless.
	RelyingPartyID string
	// AllowedOrigins are the pages that may use the passkeys, such as
	// https://app.example.com: by default only APP_FRONTEND_URL (PASSKEYS_ALLOWED_ORIGINS,
	// comma-separated).
	AllowedOrigins []string
	// AllowedTopOrigins are the pages of other origins that may embed those of AllowedOrigins
	// and use the passkeys there: by default none (PASSKEYS_ALLOWED_TOP_ORIGINS,
	// comma-separated). A browser that does not say which page is around is refused.
	AllowedTopOrigins []string
	// UserHandleSecret derives the IDs that devices know the users by
	// (PASSKEYS_USER_HANDLE_SECRET): HASH_KEY by default. Set it before changing HASH_KEY,
	// or a device keeps an old passkey next to the new one of the same user. The passkeys
	// work either way.
	UserHandleSecret string
	// Timeout is how long the browser waits for the user: 60 seconds by default
	// (PASSKEYS_TIMEOUT). The app does not enforce it: the challenge works once and lasts as
	// long as the session, since the autofill of a login page asks for the options when the
	// page opens and may use them much later.
	Timeout time.Duration
	// Throttle limits the calls of each user to the functions of both steps together: six per
	// minute by default, as in laravel/passkeys, and unlimited for cache.Limit{}.
	Throttle cache.Limit
	// GuestThrottle is Throttle for guests, counted for each core.ClientNetwork, with the same
	// default. A login takes two calls, so three people per minute can log in from one
	// network: raise it for users who share one, such as an office or a school. Behind a
	// reverse proxy, put middleware.RealIP in web.Config.Middleware, or all guests share one
	// count.
	GuestThrottle cache.Limit
}

var module = origo.Register(origo.Module[Config, Config]{
	Name: "passkeys",
	Default: Config{
		Timeout:       time.Minute,
		Throttle:      cache.Limit{Max: 6, Per: time.Minute},
		GuestThrottle: cache.Limit{Max: 6, Per: time.Minute},
	},
	Env: func(c *Config, env *origo.Env) {
		c.RelyingPartyID = env.String("RELYING_PARTY_ID", c.RelyingPartyID)
		if origins := env.List("ALLOWED_ORIGINS"); origins != nil {
			c.AllowedOrigins = origins
		}
		if origins := env.List("ALLOWED_TOP_ORIGINS"); origins != nil {
			c.AllowedTopOrigins = origins
		}
		c.UserHandleSecret = env.String("USER_HANDLE_SECRET", c.UserHandleSecret)
		c.Timeout = env.Duration("TIMEOUT", c.Timeout)
	},
	Defaults: func(c *Config, app origo.AppConfig) {
		if len(c.AllowedOrigins) == 0 {
			c.AllowedOrigins = []string{app.FrontendURL}
		}
		if u, err := url.Parse(app.FrontendURL); err == nil {
			c.RelyingPartyID = cmp.Or(c.RelyingPartyID, u.Hostname())
		}
		// Browsers compare it as written with the host of the page, which is lowercase.
		c.RelyingPartyID = strings.ToLower(c.RelyingPartyID)
	},
	Validate: validate,
	Start:    func(c Config) (Config, error) { return c, nil },
	Deploy:   deploy,
	Describe: func(c Config) string { return c.RelyingPartyID },
})

func init() {
	auth.CheckAtSetup(channel.Key{}, func(app *core.App) error {
		c, err := module.Of(app)
		if err != nil || c.UserHandleSecret != "" {
			return err
		}
		ok, err := hash.HasKey(channel.Key{}, app)
		if err == nil && !ok {
			err = errors.New("passkeys: set HASH_KEY (openssl rand -base64 32) or PASSKEYS_USER_HANDLE_SECRET: devices know a user by an ID made with it")
		}
		return err
	})
}

func deploy(c Config) []string {
	var warns []string
	if c.RelyingPartyID == "localhost" {
		warns = append(warns, "PASSKEYS_RELYING_PARTY_ID is localhost, from APP_FRONTEND_URL: passkeys work only on this machine, and never on another domain later")
	}
	var foreign, insecure bool
	for _, origin := range c.AllowedOrigins {
		u, err := url.Parse(origin)
		if err != nil {
			continue // validate reports it
		}
		foreign = foreign || !within(u.Hostname(), c.RelyingPartyID)
		insecure = insecure || !strings.EqualFold(u.Scheme, "https") && !within(u.Hostname(), "localhost")
	}
	if foreign {
		warns = append(warns, "PASSKEYS_ALLOWED_ORIGINS, or its default APP_FRONTEND_URL, has an origin whose host is not PASSKEYS_RELYING_PARTY_ID or a subdomain of it: browsers refuse passkeys there, unless a /.well-known/webauthn of the relying party lists the origin")
	}
	if insecure {
		warns = append(warns, "PASSKEYS_ALLOWED_ORIGINS, or its default APP_FRONTEND_URL, has an origin that is not https: browsers refuse passkeys there")
	}
	return warns
}

// within reports whether host is domain, which is lowercase, or a subdomain of it.
func within(host, domain string) bool {
	host = strings.ToLower(host)
	return host == domain || strings.HasSuffix(host, "."+domain)
}

func validate(c Config) error {
	var errs []error
	if protocol.ValidateRPID(c.RelyingPartyID) != nil {
		errs = append(errs, errors.New("PASSKEYS_RELYING_PARTY_ID, or the host of APP_FRONTEND_URL, must be a domain such as example.com, or localhost: browsers refuse an IP address"))
	}
	if slices.ContainsFunc(c.AllowedOrigins, notOrigin) {
		errs = append(errs, errors.New("PASSKEYS_ALLOWED_ORIGINS must list origins such as https://app.example.com"))
	}
	if slices.ContainsFunc(c.AllowedTopOrigins, notOrigin) {
		errs = append(errs, errors.New("PASSKEYS_ALLOWED_TOP_ORIGINS must list origins such as https://partner.example.com"))
	}
	if c.Timeout < time.Millisecond {
		errs = append(errs, errors.New("PASSKEYS_TIMEOUT must be positive"))
	}
	if badLimit(c.Throttle) {
		errs = append(errs, errors.New("passkeys.Config.Throttle must allow at least 1 call and have a duration, or be cache.Limit{} for no limit"))
	}
	if badLimit(c.GuestThrottle) {
		errs = append(errs, errors.New("passkeys.Config.GuestThrottle must allow at least 1 call and have a duration, or be cache.Limit{} for no limit"))
	}
	return errors.Join(errs...)
}

func notOrigin(s string) bool {
	u, err := url.Parse(s)
	return err != nil || u.Scheme != "https" && u.Scheme != "http" || u.Host == ""
}

func badLimit(l cache.Limit) bool { return l != (cache.Limit{}) && (l.Max < 1 || l.Per <= 0) }

// throttle counts a call. The limits are those of the routes of laravel/passkeys.
func (c Config) throttle(ctx context.Context) error {
	limit, key := c.Throttle, "user|"+auth.ID(ctx)
	if key == "user|" {
		limit, key = c.GuestThrottle, "network|"+core.ClientNetwork(ctx).String()
	}
	if limit == (cache.Limit{}) {
		return nil
	}
	err := cache.Hit(ctx, "passkeys", key, limit)
	e, ok := errors.AsType[cache.TooManyAttempts](err)
	if !ok {
		return err
	}
	core.SetResponseHeader(ctx, "Retry-After", strconv.Itoa(max(e.RetryAfter, 1)))
	return core.ChannelError(channel.Key{}, core.CategoryLimited, "too_many_attempts", "Too Many Attempts.")
}

// userHandle returns the ID that devices know the user by. It says nothing about the user,
// and is the same every time, so that a device replaces the passkey it has of them. It is
// text, since iOS corrupts other bytes.
func userHandle[U auth.Authenticatable](ctx context.Context, c Config, user *U) (string, error) {
	table := dbmeta.TableName(reflect.TypeFor[U]().Name())
	if named, ok := any(*user).(interface{ TableName() string }); ok {
		table = named.TableName()
	}
	message := "passkeys|" + table + "|" + (*user).AuthIdentifier()
	if c.UserHandleSecret != "" {
		mac := hmac.New(sha256.New, []byte(c.UserHandleSecret))
		mac.Write([]byte(message))
		return hex.EncodeToString(mac.Sum(nil)), nil
	}
	mac, err := hash.MAC(channel.Key{}, ctx, message)
	return hex.EncodeToString(mac), err
}

// names returns what the browser shows of user. See RegisterOptions.
func names(user auth.Authenticatable) (username, displayName string) {
	email := column(user, "email")
	username = cmp.Or(email, user.AuthIdentifier())
	if u, ok := user.(interface{ PasskeyUsername() string }); ok {
		username = u.PasskeyUsername()
	}
	displayName = cmp.Or(column(user, "name"), email, user.AuthIdentifier())
	if u, ok := user.(interface{ PasskeyDisplayName() string }); ok {
		displayName = u.PasskeyDisplayName()
	}
	return username, displayName
}

// column returns the text in the field of model for the column name, or "".
func column(model any, name string) string {
	v := reflect.ValueOf(model)
	if v.Kind() != reflect.Struct {
		return ""
	}
	for _, f := range reflect.VisibleFields(v.Type()) {
		tag, _, _ := strings.Cut(f.Tag.Get("db"), ",")
		if !f.IsExported() || f.Anonymous || cmp.Or(tag, dbmeta.Snake(f.Name)) != name {
			continue
		}
		field, err := v.FieldByIndexErr(f.Index)
		if err != nil {
			return "" // in an embedded pointer that is nil
		}
		if field.Kind() == reflect.Pointer {
			field = field.Elem()
		}
		if field.Kind() == reflect.String {
			return field.String()
		}
	}
	return ""
}
