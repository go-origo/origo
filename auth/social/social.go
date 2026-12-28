// Package social logs users in with Google, GitHub, Microsoft and the providers an app
// adds, over OAuth 2.0 and OpenID Connect. It follows the auth/social package of Laravel
// for Go.
//
// Two commands make a login. Redirect sends the browser to the provider, and User checks
// what it brings back and returns who the user is:
//
//	guest := a.Public().Branch()
//	guest.HTTP("GET /auth/google").Command(accounts.Google)
//	guest.HTTP("GET /auth/google/callback").Command(accounts.GoogleCallback)
//
//	func Google(ctx context.Context, _ core.NoInput) (core.Redirect, core.NoErrors) {
//		to, err := social.Redirect(ctx, social.Google)
//		return to, err
//	}
//
//	func GoogleCallback(ctx context.Context, in social.Callback) (core.Redirect, core.NoErrors) {
//		profile, err := social.User(ctx, social.Google, in)
//		if err != nil {
//			return core.Redirect{}, err
//		}
//		user, err := userOf(ctx, profile) // yours: by provider and ID, never by e-mail alone
//		if err != nil {
//			return core.Redirect{}, err
//		}
//		if err := auth.Login(ctx, user, false); err != nil {
//			return core.Redirect{}, err
//		}
//		home, err := origo.FrontendURL(ctx, "/home")
//		return core.Redirect{URL: home}, err
//	}
//
// The frontend links to the first one: it is a page load, not a fetch.
//
// auth.Login does not ask for a two-factor code. In an app with two-factor authentication
// call auth.LoginWithTwoFactor there, and send the browser to the page that asks for the
// code, where auth.CompleteTwoFactorChallenge finishes the login:
//
//	err = auth.LoginWithTwoFactor(ctx, user, false)
//	if errors.Is(err, auth.ErrTwoFactorRequired) {
//		challenge, err := origo.FrontendURL(ctx, "/two-factor")
//		return core.Redirect{URL: challenge}, err
//	}
//
// # Configuration
//
// On a developer's machine no account at a provider is needed. With these two variables
// every provider is a page of the app that asks who logs in:
//
//	APP_ENV=local
//	SOCIAL_DRIVER=local
//
// Anybody can log in as anybody there, so the app does not start with it unless APP_ENV
// is local or testing. Open the app at the host of APP_URL, since the cookie of localhost
// does not reach 127.0.0.1.
//
// In production, register an OAuth app at each provider you offer, with the callback URL
// APP_URL/auth/<provider>/callback, and set its credentials:
//
//	SOCIAL_GOOGLE_CLIENT_ID=...
//	SOCIAL_GOOGLE_CLIENT_SECRET=...
//
// The same goes for SOCIAL_GITHUB_ and SOCIAL_MICROSOFT_. SOCIAL_<PROVIDER>_REDIRECT_URI
// is for another callback URL, SOCIAL_GITHUB_URL for a GitHub Enterprise Server, and
// SOCIAL_MICROSOFT_TENANT for who may log in with Microsoft. Config.Providers adds other
// providers.
//
// # Finding the user
//
// Keep Profile.Provider and Profile.ID with the account, and look users up by them. Never
// log in to an existing account because the e-mail is the same: whoever can make a
// provider say an address that is not theirs, such as the administrator of any Microsoft
// organization, would take over the account. Neither is VerifiedEmail enough alone: an
// attacker can register here first, with the victim's address and a password, and wait
// for the victim to log in with a provider into the account the attacker knows the
// password of. When an account with the address exists, ask the user to log in to it the
// usual way first, and add the provider to it from there.
//
// # What is checked
//
// The state, the PKCE verifier and the nonce of a login live in the session. A callback
// counts once, within ten minutes, and only in the browser that started the login: the
// state is checked before the code goes to the provider. So the session cookie must keep
// SESSION_SAME_SITE=lax, the default: with strict the browser leaves it out when it comes
// back from the provider. ID tokens are checked for their issuer, audience, expiry and
// nonce; their signature is not, since they come straight from the provider over TLS.
package social

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/channel"
	"github.com/go-origo/origo/session"
)

// Provider names who logs users in: Google, GitHub, Microsoft, or one of
// Config.Providers. It may come from the path of a route, such as /auth/{provider}:
// Redirect and User refuse any other name with a 404.
type Provider string

const (
	// Google logs in Google accounts.
	Google Provider = "google"
	// GitHub logs in GitHub accounts, or those of the server in SOCIAL_GITHUB_URL.
	GitHub Provider = "github"
	// Microsoft logs in work, school and personal Microsoft accounts.
	Microsoft Provider = "microsoft"
)

var builtins = []Provider{Google, GitHub, Microsoft}

// variable is the name of a built-in provider in the environment variables.
func (p Provider) variable() string { return strings.ToUpper(string(p)) }

func (p Provider) label() string {
	switch p {
	case Google:
		return "Google"
	case GitHub:
		return "GitHub"
	case Microsoft:
		return "Microsoft"
	}
	return string(p)
}

// Profile is who a provider says the user is.
type Profile struct {
	// Provider is the provider that logged the user in.
	Provider Provider `json:"provider"`
	// ID is the user's ID at the provider, which never changes. Find accounts by
	// Provider and ID.
	ID string `json:"id"`
	// Name is the full name, if the provider has one.
	Name string `json:"name"`
	// Nickname is the user name, such as the one at GitHub. Google and Microsoft have none.
	Nickname string `json:"nickname"`
	// Email is the address, verified or not: see VerifiedEmail.
	Email string `json:"email"`
	// EmailVerified reports whether the provider checked that Email is the user's. For the
	// work and school accounts of Microsoft that takes the optional claim xms_edov in the
	// ID token.
	EmailVerified bool `json:"email_verified"`
	// Avatar is the URL of a picture. Microsoft sends none.
	Avatar string `json:"avatar"`
	// Token calls the provider's API as the user. It is not part of the profile's JSON.
	Token Token `json:"-"`
	// Raw is all the provider said: the claims of the ID token for Google and Microsoft,
	// the user of the API for GitHub, and what OAuth2.User sets for others. It is not part
	// of the profile's JSON.
	Raw map[string]any `json:"-"`
}

// VerifiedEmail returns Email if the provider verified it, and otherwise "". Do not log in
// to an existing account by it: see the package documentation.
func (p *Profile) VerifiedEmail() string {
	if !p.EmailVerified {
		return ""
	}
	return p.Email
}

// Token holds what a provider issued for its API. Printing and logging it hides the
// tokens. Its own JSON has them, so that an app can store it: encrypt it first, such as
// with hash.Encrypt.
type Token struct {
	// Access is the access token.
	Access string `json:"access"`
	// Refresh is the refresh token, if the provider issued one.
	Refresh string `json:"refresh,omitempty"`
	// ExpiresAt is when Access expires, or zero if the provider did not say.
	ExpiresAt time.Time `json:"expires_at,omitzero"`
	// Scopes are the scopes the user granted.
	Scopes []string `json:"scopes"`
}

// String returns the token without its secrets.
func (t Token) String() string {
	hide := func(secret string) string {
		if secret == "" {
			return `""`
		}
		return "[redacted]"
	}
	return fmt.Sprintf("{Access:%s Refresh:%s ExpiresAt:%s Scopes:%v}", hide(t.Access), hide(t.Refresh), t.ExpiresAt, t.Scopes)
}

// GoString is String for %#v.
func (t Token) GoString() string { return "social.Token" + t.String() }

// LogValue is String for slog, whose JSON handler would write the tokens.
func (t Token) LogValue() slog.Value { return slog.StringValue(t.String()) }

// The errors a command may return as they are, without declaring them.
var (
	// ErrNotConfigured is returned for a provider without credentials. Clients get a 404,
	// and the log a warning that names what to set.
	ErrNotConfigured error = core.ChannelError(channel.Key{}, core.CategoryNotFound, "not_found", "Not Found")
	// ErrDenied is returned by User when the user canceled at the provider. Clients get
	// a 403.
	ErrDenied error = core.ChannelError(channel.Key{}, core.CategoryForbidden, "login_canceled", "The login was cancelled.")
	// ErrInvalidState is returned by User for a callback that is not of a login this
	// browser started, or that was used or left waiting for ten minutes. Clients get a 403.
	ErrInvalidState error = core.ChannelError(channel.Key{}, core.CategoryForbidden, "login_expired", "The login has expired. Please try again.")

	errUnknown = core.ChannelError(channel.Key{}, core.CategoryNotFound, "not_found", "Not Found")
)

// ProviderError is returned by User when a provider fails, refuses the code or sends
// something that can't be trusted. Clients get a 502 without Reason, which is logged.
type ProviderError struct {
	// Provider is the provider that failed.
	Provider Provider
	// Reason says what happened, for the log. It holds no response body. The error text it
	// quotes from the provider or OAuth2.User loses the secrets of the login and e-mail
	// addresses first.
	Reason string
}

// Error returns Reason.
func (e *ProviderError) Error() string { return "social: " + e.Reason }

// Unwrap returns the public error of origo that the channels show.
func (e *ProviderError) Unwrap() error { return errProvider }

var errProvider = func() error {
	e := core.ChannelError(channel.Key{}, core.CategoryUnavailable, "login_provider_failed", "The login provider is not available. Please try again.")
	e.Tag = reflect.StructTag(fmt.Sprintf(`http:"status=%d"`, http.StatusBadGateway))
	return e
}()

func providerError(provider Provider, format string, args ...any) error {
	return &ProviderError{Provider: provider, Reason: fmt.Sprintf(format, args...)}
}

// Options changes one login: see RedirectWith.
type Options struct {
	// Scopes are asked for besides those of the provider, such as "repo" at GitHub.
	Scopes []string
	// Params are added to the address of the provider's login page, such as "prompt" or
	// "login_hint". RedirectWith fails for one that it sets itself, such as "state".
	Params url.Values
}

// reserved are the parameters RedirectWith sets.
var reserved = []string{"client_id", "redirect_uri", "response_type", "scope", "state", "nonce", "code_challenge", "code_challenge_method"}

// Callback is the input of the command the provider sends the browser back to. Embed it to
// take more, such as the provider from the path.
type Callback struct {
	Code  string `json:"code" http:"query=code"`
	State string `json:"state" http:"query=state"`
	// Error is why the provider refused, such as "access_denied".
	Error string `json:"error" http:"query=error"`
}

// loginTTL is how long the user may take at the provider.
const loginTTL = 10 * time.Minute

// pendingLogin is a login that waits for its callback, in the session.
type pendingLogin struct {
	State       string    `json:"state"`
	Verifier    string    `json:"verifier"` // of PKCE
	Nonce       string    `json:"nonce"`
	CallbackURL string    `json:"callback_url"`
	ExpiresAt   time.Time `json:"expires_at"`
}

func newLogin(ctx context.Context, callbackURL string) pendingLogin {
	return pendingLogin{
		State: rand.Text(), Verifier: rand.Text() + rand.Text(), Nonce: rand.Text(),
		CallbackURL: callbackURL, ExpiresAt: core.Now(ctx).Add(loginTTL),
	}
}

// challenge is the S256 code challenge of PKCE.
func challenge(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

func sessionKey(provider Provider) string { return "_social." + string(provider) }

// Redirect starts a login: it returns the redirect to the login page of provider, for a
// command to return. The command must be a GET route that a browser opens, since the login
// waits for its callback in the session.
//
// It fails with ErrNotConfigured when the credentials of provider are not set, and with a
// 404 for an unknown one.
func Redirect(ctx context.Context, provider Provider) (core.Redirect, error) {
	return RedirectWith(ctx, provider, Options{})
}

// RedirectWith is Redirect with more scopes or parameters:
//
//	to, err := social.RedirectWith(ctx, social.GitHub, social.Options{Scopes: []string{"repo"}})
func RedirectWith(ctx context.Context, provider Provider, options Options) (core.Redirect, error) {
	for name := range options.Params {
		if slices.Contains(reserved, name) {
			return core.Redirect{}, fmt.Errorf("social: Options.Params can't set %s, which a login sets itself", name)
		}
	}
	b, client, err := backendOf(ctx, provider)
	if err != nil {
		return core.Redirect{}, err
	}
	if err := needsSession(ctx); err != nil {
		return core.Redirect{}, err
	}
	callbackURL, err := client.callbackURL(ctx, provider)
	if err != nil {
		return core.Redirect{}, err
	}
	login := newLogin(ctx, callbackURL)
	to, err := b.authorizeURL(login, options)
	if err != nil {
		return core.Redirect{}, err
	}
	session.Put(ctx, sessionKey(provider), login)
	return core.Redirect{URL: to}, nil
}

// User checks the callback of a login that Redirect started and returns who logged in. It
// does not log them in here: that is auth.Login or auth.LoginWithTwoFactor, once the app
// knows their account.
//
// It fails with ErrDenied when the user canceled, ErrInvalidState when the callback is not
// of a login of this browser, ErrNotConfigured, and a *ProviderError when the provider
// failed. A command that returns them answers with a JSON problem; to show a page instead,
// redirect to the frontend:
//
//	if errors.Is(err, social.ErrDenied) || errors.Is(err, social.ErrInvalidState) {
//		login, err := origo.FrontendURL(ctx, "/login?error=social")
//		return core.Redirect{URL: login}, err
//	}
func User(ctx context.Context, provider Provider, in Callback) (*Profile, error) {
	profile, err := user(ctx, provider, in)
	if failed, ok := errors.AsType[*ProviderError](err); ok {
		level := slog.LevelError
		if errors.Is(ctx.Err(), context.Canceled) {
			level = slog.LevelDebug // the visitor left: the provider did not fail
		}
		slog.Log(ctx, level, "social: a login failed at the provider", "provider", provider, "reason", failed.Reason)
	}
	return profile, err
}

func user(ctx context.Context, provider Provider, in Callback) (*Profile, error) {
	b, client, err := backendOf(ctx, provider)
	if err != nil {
		return nil, err
	}
	if err := needsSession(ctx); err != nil {
		return nil, err
	}
	login, ok := session.Value[pendingLogin](ctx, sessionKey(provider))
	if !ok {
		if in.State != "" {
			warnNoLogin(ctx, provider, client)
		}
		return nil, ErrInvalidState
	}
	// A wrong state leaves the login pending: any site can send the browser here.
	if subtle.ConstantTimeCompare([]byte(in.State), []byte(login.State)) != 1 {
		return nil, ErrInvalidState
	}
	session.Forget(ctx, sessionKey(provider))
	switch {
	case !core.Now(ctx).Before(login.ExpiresAt):
		return nil, ErrInvalidState
	case in.Error == "access_denied":
		return nil, ErrDenied
	case in.Error != "":
		return nil, providerError(provider, "%s returned %s to the callback", provider.label(), redact(in.Error))
	case in.Code == "":
		return nil, ErrInvalidState
	}
	profile, err := b.profile(ctx, login, in.Code)
	if err != nil {
		return nil, err
	}
	profile.Provider = provider
	return profile, nil
}

// warnNoLogin says why a callback finds no login in the session. To the client it is an
// expired one, which would send a developer the wrong way.
func warnNoLogin(ctx context.Context, provider Provider, client Client) {
	host := "the host of the callback URL"
	if address, err := client.callbackURL(ctx, provider); err == nil {
		if u, err := url.Parse(address); err == nil {
			host = u.Scheme + "://" + u.Host
		}
	}
	slog.WarnContext(ctx, "social: no login waits in the session of this callback: it was used before, or the browser sent no session cookie. Open the app at "+
		host+", as cookies belong to one host, and keep SESSION_SAME_SITE=lax", "provider", provider)
}

func needsSession(ctx context.Context) error {
	switch {
	case core.Current(ctx).Channel == "ws":
		return fmt.Errorf("social: a login needs an HTTP route: %w", session.ErrReadOnly)
	case !session.HasSession(ctx):
		return fmt.Errorf("social: a login needs an HTTP route: %w", session.ErrNoSession)
	}
	return nil
}

// callbackURL is where the provider sends the browser back to.
func (c Client) callbackURL(ctx context.Context, provider Provider) (string, error) {
	switch {
	case c.RedirectURI == "":
		return origo.URL(ctx, "/auth/"+string(provider)+"/callback")
	case strings.HasPrefix(c.RedirectURI, "/"):
		return origo.URL(ctx, c.RedirectURI)
	}
	return c.RedirectURI, nil
}

var emails = regexp.MustCompile(`\S+@\S+`)

// redact makes a text of a provider or the app fit for the log, without secrets and e-mail
// addresses.
func redact(s string, secrets ...string) string {
	for _, secret := range secrets {
		if secret != "" {
			s = strings.ReplaceAll(s, secret, "[redacted]")
		}
	}
	s = emails.ReplaceAllString(s, "[redacted]")
	const limit = 300
	if len(s) > limit {
		s = strings.ToValidUTF8(s[:limit], "") + "..."
	}
	return s
}
