package social

import (
	"cmp"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/core"

	"github.com/go-origo/origo/auth/social/internal/testhook"
)

// OAuth2 is a provider an app adds with Config.Providers, such as GitLab, Keycloak or
// Discord. socialtest.Run checks one without an account.
type OAuth2 struct {
	// AuthorizeURL is the login page of the provider. It may have a query of its own.
	AuthorizeURL string
	// TokenURL is where the code of the callback is exchanged for tokens. The credentials
	// go in the form.
	TokenURL string
	// ClientID identifies the app. While it is empty, a login fails with ErrNotConfigured.
	ClientID string
	// ClientSecret is empty for a provider that needs none.
	ClientSecret string
	// RedirectURI is the callback URL registered with the provider, or a path of this app.
	// By default it is APP_URL/auth/<provider>/callback.
	RedirectURI string
	// Scopes are asked for on every login.
	Scopes []string
	// User returns the profile of the user token belongs to, as UserInfo does. An error, or
	// a profile without ID, fails the login with a *ProviderError, and the text of the error
	// is logged. Set EmailVerified only from a field in which the provider says that it
	// checked the address.
	User func(ctx context.Context, token Token) (*Profile, error)
}

func (o OAuth2) flow(provider Provider) *flow {
	f := &flow{
		provider: provider, client: Client{ClientID: o.ClientID, ClientSecret: o.ClientSecret, RedirectURI: o.RedirectURI},
		authorize: o.AuthorizeURL, token: o.TokenURL, scopes: o.Scopes,
		user: func(ctx context.Context, _ pendingLogin, issued *tokens) (*Profile, error) {
			found, err := o.User(ctx, issued.token())
			if err != nil {
				reason := redact(withoutURL(err).Error(), issued.AccessToken, issued.RefreshToken, issued.IDToken, o.ClientSecret)
				return nil, providerError(provider, "couldn't fetch the %s profile: %s", provider.label(), reason)
			}
			if found == nil || found.ID == "" {
				return nil, providerError(provider, "the %s profile has no ID", provider.label())
			}
			return new(*found), nil // User may keep its own
		},
	}
	if o.ClientID == "" {
		f.missing = fmt.Sprintf("set the ClientID of the provider %s to log in with it", provider)
	}
	return f
}

// UserInfo returns an OAuth2.User for the user info endpoint of an OpenID Connect
// provider at address. The claims sub, name, preferred_username, email, email_verified and
// picture fill the profile, and Raw has all of them. Ask for the scope "openid".
//
// Whoever administers the provider decides which addresses are verified.
func UserInfo(address string) func(ctx context.Context, token Token) (*Profile, error) {
	return func(ctx context.Context, token Token) (*Profile, error) {
		var claims map[string]any
		header := http.Header{"Authorization": {"Bearer " + token.Access}, "Accept": {"application/json"}}
		if err := getJSON(ctx, address, header, &claims); err != nil {
			return nil, err
		}
		email, verified := text(claims, "email"), claims["email_verified"]
		profile := &Profile{
			ID:            text(claims, "sub"),
			Name:          text(claims, "name"),
			Nickname:      text(claims, "preferred_username"),
			Email:         email,
			EmailVerified: email != "" && (verified == true || verified == "true"),
			Avatar:        text(claims, "picture"),
			Raw:           claims,
		}
		if profile.ID == "" {
			return nil, errors.New("the user info has no sub")
		}
		return profile, nil
	}
}

// flow is the authorization code flow with PKCE at one provider.
type flow struct {
	provider         Provider
	client           Client
	missing          string // what to set before anybody can log in, or ""
	authorize, token string // the endpoints
	scopes           []string
	nonce            bool // the provider sends an ID token
	user             func(ctx context.Context, login pendingLogin, issued *tokens) (*Profile, error)
}

func (f *flow) configured() bool { return f.missing == "" }

func (f *flow) authorizeURL(login pendingLogin, options Options) (string, error) {
	to, err := url.Parse(f.authorize)
	if err != nil {
		return "", errors.New("social: the login page of the provider is not a URL")
	}
	scopes := slices.Clone(f.scopes)
	for _, scope := range options.Scopes {
		if !slices.Contains(scopes, scope) {
			scopes = append(scopes, scope)
		}
	}
	query := to.Query()
	maps.Copy(query, options.Params)
	query.Set("client_id", f.client.ClientID)
	query.Set("redirect_uri", login.CallbackURL)
	query.Set("response_type", "code")
	query.Set("scope", strings.Join(scopes, " "))
	query.Set("state", login.State)
	query.Set("code_challenge", challenge(login.Verifier))
	query.Set("code_challenge_method", "S256")
	if f.nonce {
		query.Set("nonce", login.Nonce)
	}
	to.RawQuery = query.Encode()
	return to.String(), nil
}

func (f *flow) profile(ctx context.Context, login pendingLogin, code string) (*Profile, error) {
	issued, err := f.exchange(ctx, login, code)
	if err != nil {
		return nil, err
	}
	profile, err := f.user(ctx, login, issued)
	if err != nil {
		return nil, err
	}
	profile.Token = issued.token()
	return profile, nil
}

// tokens is the answer of a token endpoint.
type tokens struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	ExpiresIn    int64  `json:"expires_in"`
	Scope        string `json:"scope"`
	IDToken      string `json:"id_token"`

	issued time.Time
}

func (t *tokens) token() Token {
	token := Token{
		Access:  t.AccessToken,
		Refresh: t.RefreshToken,
		// GitHub separates them with commas.
		Scopes: strings.FieldsFunc(t.Scope, func(r rune) bool { return r == ' ' || r == ',' }),
	}
	if t.ExpiresIn > 0 {
		token.ExpiresAt = t.issued.Add(time.Duration(t.ExpiresIn) * time.Second)
	}
	return token
}

func (f *flow) exchange(ctx context.Context, login pendingLogin, code string) (*tokens, error) {
	form := url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"redirect_uri":  {login.CallbackURL},
		"code_verifier": {login.Verifier},
		"client_id":     {f.client.ClientID},
	}
	if f.client.ClientSecret != "" {
		form.Set("client_secret", f.client.ClientSecret)
	}
	name := f.provider.label()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, f.token, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, providerError(f.provider, "the token endpoint of %s is not a URL", name)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	status, body, err := send(req)
	if err != nil {
		return nil, providerError(f.provider, "couldn't reach the token endpoint of %s: %v", name, err)
	}
	// GitHub refuses with status 200.
	var refused struct {
		Error       string `json:"error"`
		Description string `json:"error_description"`
	}
	if json.Unmarshal(body, &refused) == nil && refused.Error != "" {
		reason := refused.Error
		if refused.Description != "" {
			reason += ": " + refused.Description
		}
		return nil, providerError(f.provider, "%s refused the code with HTTP %d and %s", name, status,
			redact(reason, f.client.ClientSecret, login.Verifier, code))
	}
	if status < 200 || status > 299 {
		return nil, providerError(f.provider, "%s refused the code with HTTP %d", name, status)
	}
	issued := &tokens{issued: core.Now(ctx)}
	if err := json.Unmarshal(body, issued); err != nil {
		if e, ok := errors.AsType[*json.SemanticError](err); ok && e.JSONPointer != "" {
			return nil, providerError(f.provider, "the answer of %s has the wrong JSON type at %s", name, e.JSONPointer)
		}
		return nil, providerError(f.provider, "the answer of %s is not a valid JSON object", name)
	}
	if issued.AccessToken == "" {
		return nil, providerError(f.provider, "the answer of %s has no access token", name)
	}
	return issued, nil
}

const (
	// httpTimeout bounds each request to a provider.
	httpTimeout = 15 * time.Second
	maxResponse = 1 << 20
)

var httpClient = &http.Client{
	Timeout: httpTimeout,
	// A 307 would take the client secret and the code along.
	CheckRedirect: func(req *http.Request, via []*http.Request) error {
		switch first := via[0].URL; {
		case req.URL.Scheme != first.Scheme || req.URL.Host != first.Host:
			return errors.New("it redirects to another host")
		case len(via) >= 5:
			return errors.New("it redirects too often")
		}
		return nil
	},
}

// send returns the status and the body of the answer to req. Its error has no URL.
func send(req *http.Request) (int, []byte, error) {
	res, err := httpClient.Do(req)
	if err != nil {
		return 0, nil, withoutURL(err)
	}
	defer func() { _ = res.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(res.Body, maxResponse))
	return res.StatusCode, body, err
}

// withoutURL returns the cause of an error of net/http, whose text has the URL, and with it
// maybe a token.
func withoutURL(err error) error {
	if e, ok := errors.AsType[*url.Error](err); ok {
		return e.Err
	}
	return err
}

func getJSON(ctx context.Context, address string, header http.Header, dst any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, address, http.NoBody)
	if err != nil {
		return errors.New("the address is not a URL")
	}
	req.Header = header
	status, body, err := send(req)
	if err != nil {
		return err
	}
	if status < 200 || status > 299 {
		return fmt.Errorf("HTTP %d", status)
	}
	if json.Unmarshal(body, dst) != nil {
		return errors.New("the answer is not the expected JSON")
	}
	return nil
}

func text(values map[string]any, name string) string {
	s, _ := values[name].(string)
	return s
}

// userAgent names the app, which the API of GitHub requires.
func userAgent(ctx context.Context) string {
	app, _ := origo.AppOf(ctx)
	return cmp.Or(app.Name, "origo")
}

func init() {
	testhook.Login = func(ctx context.Context, provider any, callbackURL string, visit func(authorizeURL string) (code string)) (any, error) {
		f, login := provider.(OAuth2).flow("custom"), newLogin(ctx, callbackURL)
		to, err := f.authorizeURL(login, Options{})
		if err != nil {
			return nil, err
		}
		profile, err := f.profile(ctx, login, visit(to))
		return profile, err
	}
}
