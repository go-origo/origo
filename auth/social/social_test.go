package social_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/cli"
	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/session"
	"github.com/go-origo/origo/session/sessiontest"
	origotest "github.com/go-origo/origo/testing"
	"github.com/go-origo/origo/web"

	"github.com/go-origo/origo/auth/social"
)

type app struct{ core.Core[app] }

type callback struct {
	Provider social.Provider `json:"provider"`
	social.Callback
}

// env is an app with one pair of routes for every provider.
type env struct {
	t       *testing.T
	client  *origotest.Client
	browser *sessiontest.Browser
	options social.Options
	profile *social.Profile // of the last login
	err     error           // of the last callback
	log     bytes.Buffer
}

func options(e *env, vars map[string]string, configure func(*social.Config)) origo.Options[app] {
	return origo.Options[app]{
		Config: origo.Config{Name: "shop", Channels: []core.Channel{web.New(web.Config{}), cli.New(cli.Config{})}},
		Env:    origo.NewEnv(vars),
		Configure: func(cfg *origo.Config, _ *origo.Env) {
			if configure != nil {
				configure(origo.Section[social.Config](cfg))
			}
		},
		Register: func(a *app) {
			a.HTTP("GET /auth/{provider}").CLI("login").Command(func(ctx context.Context, in struct {
				Provider social.Provider `json:"provider"`
			}) (core.Redirect, core.NoErrors) {
				to, err := social.RedirectWith(ctx, in.Provider, e.options)
				return to, err
			})
			a.HTTP("GET /auth/{provider}/callback").Command(func(ctx context.Context, in callback) (*social.Profile, core.NoErrors) {
				e.profile, e.err = social.User(ctx, in.Provider, in.Callback)
				return e.profile, e.err
			})
		},
	}
}

func start(t *testing.T, vars map[string]string, configure func(*social.Config), opts ...origotest.Option) *env {
	t.Helper()
	e := &env{t: t}
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&e.log, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	e.client = origotest.New(t, options(e, vars, configure), opts...)
	e.browser = sessiontest.NewBrowser(e.client)
	return e
}

var credentials = map[string]string{
	"SOCIAL_GOOGLE_CLIENT_ID": "client", "SOCIAL_GOOGLE_CLIENT_SECRET": "hush-secret",
	"SOCIAL_GITHUB_CLIENT_ID": "client", "SOCIAL_GITHUB_CLIENT_SECRET": "hush-secret",
	"SOCIAL_MICROSOFT_CLIENT_ID": "client", "SOCIAL_MICROSOFT_CLIENT_SECRET": "hush-secret",
	"APP_URL": "https://api.example.com",
}

// begin starts a login and returns the login page the browser is sent to.
func (e *env) begin(provider social.Provider) *url.URL {
	e.t.Helper()
	to, err := url.Parse(e.browser.HTTP("GET /auth/" + string(provider)).Status(302).Headers.Get("Location"))
	if err != nil {
		e.t.Fatal(err)
	}
	return to
}

func (e *env) callback(provider social.Provider, query string) *origotest.Result {
	e.t.Helper()
	return e.browser.HTTP("GET /auth/" + string(provider) + "/callback?" + query)
}

// login logs in at provider with the code "code".
func (e *env) login(provider social.Provider) *origotest.Result {
	e.t.Helper()
	return e.callback(provider, "code=code&state="+e.begin(provider).Query().Get("state"))
}

// provider stands in for the servers of the providers. An answer, by host and path, is a
// body, or "status|body"; "to URL" as the body redirects.
type provider struct {
	e       *env
	page    *url.URL
	answers map[string]string
	claims  map[string]any // of the ID token
	token   url.Values     // the last token request
	headers http.Header    // of the last API request
}

func (p *provider) RoundTrip(r *http.Request) (*http.Response, error) {
	status, body := http.StatusOK, p.answers[r.URL.Host+r.URL.Path]
	if r.Method == http.MethodPost {
		raw, _ := io.ReadAll(r.Body)
		p.token, _ = url.ParseQuery(string(raw))
		if p.claims != nil {
			payload, _ := json.Marshal(p.claims)
			body = strings.Replace(body, "{id_token}", "e30."+base64.RawURLEncoding.EncodeToString(payload)+".sig", 1)
		}
	} else {
		p.headers = r.Header
	}
	if code, rest, ok := strings.Cut(body, "|"); ok {
		_, _ = fmt.Sscan(code, &status)
		body = rest
	}
	res := &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body)), Request: r}
	if location, ok := strings.CutPrefix(body, "to "); ok {
		res.Header.Set("Location", location)
	}
	if body == "" {
		return nil, errors.New("connection refused")
	}
	return res, nil
}

const tokenAnswer = `{"access_token":"hush-access","refresh_token":"hush-refresh","expires_in":3600,"scope":"openid email","id_token":"{id_token}"}`

func google(t *testing.T, e *env, change map[string]any) *provider {
	p := &provider{e: e, answers: map[string]string{"oauth2.googleapis.com/token": tokenAnswer}, claims: map[string]any{
		"iss": "https://accounts.google.com", "aud": "client", "exp": time.Now().Add(time.Hour).Unix(), "sub": "g-1",
		"name": "Eva", "email": "eva@example.com", "email_verified": true, "picture": "https://example.com/eva.png", "hd": "example.com",
	}}
	for k, v := range change {
		p.claims[k] = v
	}
	social.ReplaceProviders(t, p)
	return p
}

// login logs in at a provider that puts the nonce of the login page in the ID token.
func (p *provider) login(name social.Provider) *origotest.Result {
	p.e.t.Helper()
	p.page = p.e.begin(name)
	if _, set := p.claims["nonce"]; !set {
		p.claims["nonce"] = p.page.Query().Get("nonce")
	}
	// Google adds parameters that the app does not read.
	return p.e.callback(name, "code=hush-code&scope=openid&authuser=0&state="+p.page.Query().Get("state"))
}

func TestGoogle(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	e := start(t, credentials, nil, origotest.WithConfig(func(c *origo.Config) { c.Clock = func() time.Time { return now } }))
	p := google(t, e, nil)
	r := p.login(social.Google).OK()

	q := p.page.Query()
	if got := p.page.Scheme + "://" + p.page.Host + p.page.Path; got != "https://accounts.google.com/o/oauth2/v2/auth" {
		t.Errorf("the login page is %s", got)
	}
	for name, want := range map[string]string{
		"client_id": "client", "redirect_uri": "https://api.example.com/auth/google/callback", "response_type": "code",
		"scope": "openid email profile", "code_challenge_method": "S256",
	} {
		if got := q.Get(name); got != want {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
	}
	for name, want := range map[string]string{
		"grant_type": "authorization_code", "code": "hush-code", "redirect_uri": q.Get("redirect_uri"),
		"client_id": "client", "client_secret": "hush-secret",
	} {
		if got := p.token.Get(name); got != want {
			t.Errorf("the token request has %s = %q, want %q", name, got, want)
		}
	}
	sum := sha256.Sum256([]byte(p.token.Get("code_verifier")))
	if base64.RawURLEncoding.EncodeToString(sum[:]) != q.Get("code_challenge") {
		t.Error("the code verifier is not that of the challenge")
	}
	want := social.Token{Access: "hush-access", Refresh: "hush-refresh", ExpiresAt: now.Add(time.Hour), Scopes: []string{"openid", "email"}}
	if got := e.profile; got.Provider != social.Google || got.ID != "g-1" || got.Name != "Eva" || got.VerifiedEmail() != "eva@example.com" ||
		got.Avatar != "https://example.com/eva.png" || got.Raw["hd"] != "example.com" || !reflect.DeepEqual(got.Token, want) {
		t.Errorf("the profile is %+v", got)
	}

	// Neither the JSON of a profile nor the log has its tokens.
	slog.Info("login", "profile", e.profile, "token", e.profile.Token)
	for name, s := range map[string]string{"response": string(r.Body), "log": e.log.String(), "text": fmt.Sprintf("%+v %#v", e.profile, e.profile.Token)} {
		if strings.Contains(s, "hush") {
			t.Errorf("the %s has a token: %s", name, s)
		}
	}
	// A token itself can be stored.
	raw, _ := json.Marshal(e.profile.Token)
	var stored social.Token
	if err := json.Unmarshal(raw, &stored); err != nil || stored.Access != "hush-access" {
		t.Errorf("the stored token is %#v, %v", stored, err)
	}
}

func TestIDTokenIsChecked(t *testing.T) {
	for name, change := range map[string]map[string]any{
		"iss":          {"iss": "https://accounts.example.com"},
		"aud":          {"aud": "another client"},
		"aud, several": {"aud": []string{"a", "b"}},
		"exp":          {"exp": time.Now().Add(-time.Minute).Unix()},
		"exp, missing": {"exp": nil},
		"nonce":        {"nonce": "of another login"},
		"sub":          {"sub": ""},
	} {
		t.Run(name, func(t *testing.T) {
			e := start(t, credentials, nil)
			google(t, e, change).login(social.Google).Status(502).Code("login_provider_failed")
			claim, _, _ := strings.Cut(name, ",")
			if failed, ok := errors.AsType[*social.ProviderError](e.err); !ok || !strings.HasSuffix(failed.Reason, " "+claim) {
				t.Errorf("the error is %v", e.err)
			}
		})
	}
	e := start(t, credentials, nil)
	google(t, e, map[string]any{"iss": "accounts.google.com", "aud": []string{"other", "client"}, "email_verified": false}).login(social.Google).OK()
	if e.profile.VerifiedEmail() != "" || e.profile.Email != "eva@example.com" {
		t.Errorf("the profile is %+v", e.profile)
	}
}

func TestMicrosoft(t *testing.T) {
	const work, personal = "11111111-1111-1111-1111-111111111111", "9188040d-6c67-4c5b-b112-36a304b66dad"
	for _, tt := range []struct {
		name, tenant string
		change       map[string]any
		status       int
		verified     bool
	}{
		{"work account", work, nil, 200, false},
		// The provider's own word does not count: an administrator chooses the address.
		{"email_verified", work, map[string]any{"email_verified": true}, 200, false},
		{"owner of the domain", work, map[string]any{"xms_edov": true}, 200, true},
		{"not the owner of the domain", work, map[string]any{"xms_edov": "0"}, 200, false},
		{"personal account", personal, nil, 200, true},
		{"issuer of another tenant", work, map[string]any{"iss": "https://login.microsoftonline.com/" + personal + "/v2.0"}, 502, false},
		{"no tenant", work, map[string]any{"tid": nil}, 502, false},
		{"no ID", work, map[string]any{"oid": nil}, 502, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			e := start(t, credentials, nil)
			p := google(t, e, map[string]any{"iss": "https://login.microsoftonline.com/" + tt.tenant + "/v2.0", "tid": tt.tenant, "oid": "m-1", "email_verified": nil})
			for k, v := range tt.change {
				p.claims[k] = v
			}
			p.answers["login.microsoftonline.com/common/oauth2/v2.0/token"] = tokenAnswer
			p.login(social.Microsoft).Status(tt.status)
			if tt.status == 200 && (e.profile.ID != "m-1" || e.profile.EmailVerified != tt.verified) {
				t.Errorf("the profile is %+v", e.profile)
			}
		})
	}
	vars := map[string]string{"SOCIAL_MICROSOFT_TENANT": work}
	for k, v := range credentials {
		vars[k] = v
	}
	if got := start(t, vars, nil).begin(social.Microsoft).Path; got != "/"+work+"/oauth2/v2.0/authorize" {
		t.Errorf("the login page of a tenant is %s", got)
	}
}

func TestGitHub(t *testing.T) {
	const user = `{"id":583231,"login":"octo","name":"Eva","email":"public@example.com","avatar_url":"https://example.com/a.png","company":"Shop"}`
	for _, tt := range []struct {
		name, emails, email string
		verified            bool
	}{
		{"primary address", `[{"email":"old@example.com","primary":false,"verified":true},{"email":"eva@example.com","primary":true,"verified":true}]`, "eva@example.com", true},
		{"primary address, not verified", `[{"email":"eva@example.com","primary":true,"verified":false}]`, "eva@example.com", false},
		{"no access to the addresses", `404|{"message":"Not Found"}`, "public@example.com", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			e := start(t, credentials, nil)
			p := &provider{e: e, answers: map[string]string{
				"github.com/login/oauth/access_token": `{"access_token":"hush-access","scope":"read:user,user:email"}`,
				"api.github.com/user":                 user, "api.github.com/user/emails": tt.emails,
			}}
			social.ReplaceProviders(t, p)
			e.login(social.GitHub).OK()
			if got := e.profile; got.ID != "583231" || got.Nickname != "octo" || got.Email != tt.email || got.EmailVerified != tt.verified ||
				got.Raw["company"] != "Shop" || !reflect.DeepEqual(got.Token.Scopes, []string{"read:user", "user:email"}) || !got.Token.ExpiresAt.IsZero() {
				t.Errorf("the profile is %+v", got)
			}
			if p.headers.Get("Authorization") != "Bearer hush-access" || p.headers.Get("User-Agent") != "shop" {
				t.Errorf("the API got %v", p.headers)
			}
		})
	}
	t.Run("Enterprise Server", func(t *testing.T) {
		vars := map[string]string{"SOCIAL_GITHUB_URL": "https://git.example.com/"}
		for k, v := range credentials {
			vars[k] = v
		}
		e := start(t, vars, nil)
		social.ReplaceProviders(t, &provider{e: e, answers: map[string]string{
			"git.example.com/login/oauth/access_token": `{"access_token":"a"}`,
			"git.example.com/api/v3/user":              user, "git.example.com/api/v3/user/emails": `[]`,
		}})
		if got := e.begin(social.GitHub); got.Host != "git.example.com" {
			t.Errorf("the login page is %s", got)
		}
		e.login(social.GitHub).OK()
	})
}

func TestStateIsChecked(t *testing.T) {
	now := time.Now()
	e := start(t, credentials, nil, origotest.WithConfig(func(c *origo.Config) { c.Clock = func() time.Time { return now } }))
	p := google(t, e, nil)
	expired := func(r *origotest.Result) {
		t.Helper()
		r.Status(403).Code("login_expired")
		if !errors.Is(e.err, social.ErrInvalidState) || p.token != nil {
			t.Errorf("the error is %v, and the provider got %v", e.err, p.token)
		}
	}
	expired(e.callback(social.Google, "code=code&state="))
	if e.log.Len() != 0 {
		t.Errorf("the log has %s", e.log.String())
	}
	// A session without a login, such as that of 127.0.0.1 instead of localhost.
	expired(e.callback(social.Google, "code=code&state=hush"))
	if got := e.log.String(); !strings.Contains(got, `"level":"WARN"`) || !strings.Contains(got, "Open the app at https://api.example.com,") || strings.Contains(got, "hush") {
		t.Errorf("the log has %s", got)
	}
	state := e.begin(social.Google).Query().Get("state")
	expired(e.callback(social.Google, "code=code"))
	expired(e.callback(social.Google, "code=code&state=wrong"))
	expired(e.callback(social.GitHub, "code=code&state="+state))
	expired(e.callback(social.Google, "error=access_denied&state=wrong"))

	// Another browser.
	mine := e.browser
	e.browser = sessiontest.NewBrowser(e.client)
	expired(e.callback(social.Google, "code=code&state="+state))
	e.begin(social.Google)
	expired(e.callback(social.Google, "code=code&state="+state))
	e.browser = mine

	// Late.
	now = now.Add(10 * time.Minute)
	expired(e.callback(social.Google, "code=code&state="+state))
	state = e.begin(social.Google).Query().Get("state")
	expired(e.callback(social.Google, "state="+state)) // no code

	// A wrong state does not end the login, but a success does.
	q := e.begin(social.Google).Query()
	p.claims["nonce"], p.claims["exp"] = q.Get("nonce"), now.Add(time.Hour).Unix()
	expired(e.callback(social.Google, "code=code&state=wrong"))
	e.callback(social.Google, "code=code&state="+q.Get("state")).OK()
	p.token = nil
	expired(e.callback(social.Google, "code=code&state="+q.Get("state")))
}

func TestDeniedAndFailedLogins(t *testing.T) {
	e := start(t, credentials, nil)
	p := google(t, e, nil)
	state := e.begin(social.Google).Query().Get("state")
	e.callback(social.Google, "error=access_denied&state="+state).Status(403).Code("login_canceled")
	if !errors.Is(e.err, social.ErrDenied) {
		t.Errorf("the error is %v", e.err)
	}
	e.callback(social.Google, "code=code&state="+state).Status(403).Code("login_expired")

	state = e.begin(social.Google).Query().Get("state")
	r := e.callback(social.Google, "error=server_error&state="+state).Status(502)
	if strings.Contains(string(r.Body), "server_error") || !strings.Contains(e.log.String(), "server_error") {
		t.Errorf("the client got %s, and the log %s", r.Body, e.log.String())
	}

	for answer, reason := range map[string]string{
		"":                          "connection refused",
		"500|oops hush":             "HTTP 500",
		`200|{"token_type":"hush"}`: "no access token",
		`{"access_token":"hush","expires_in":"3600"}`: "wrong JSON type at /expires_in",
		"access_token=hush":                           "not a valid JSON object",
		`["hush"]`:                                    "not a valid JSON object",
		`400|{"error":"invalid_grant","error_description":"code hush-code of eva@example.com with hush-secret"}`: "invalid_grant: code [redacted] of [redacted] with [redacted]",
		`{"access_token":"hush"}`:                                         "no valid ID token",
		"307|to https://evil.test/":                                       "another host",
		"307|to http://oauth2.googleapis.com/token":                       "another host",
		`400|{"error":"invalid_grant","error_description":"Bad Request"}`: "HTTP 400 and invalid_grant: Bad Request",
	} {
		e.log.Reset()
		p.answers["oauth2.googleapis.com/token"] = answer
		r := p.login(social.Google).Status(502).Code("login_provider_failed")
		if got := string(r.Body); strings.Contains(got, "hush") || strings.Contains(got, "oogle") {
			t.Errorf("the client got %s", got)
		}
		if got := e.log.String(); !strings.Contains(got, reason) || strings.Contains(got, "hush") || strings.Contains(got, "code=") || strings.Contains(got, "@") {
			t.Errorf("the log has %s, want %s", got, reason)
		}
	}
}

func TestAVisitorWhoLeavesIsNoFailure(t *testing.T) {
	e := start(t, credentials, nil)
	state := e.begin(social.Google).Query().Get("state")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	social.ReplaceProviders(t, transport(func(r *http.Request) (*http.Response, error) {
		cancel()
		<-r.Context().Done()
		return nil, r.Context().Err()
	}))
	e.browser.HTTP("GET /auth/google/callback?code=code&state="+state, origotest.Context(ctx))
	if _, ok := errors.AsType[*social.ProviderError](e.err); !ok || strings.Contains(e.log.String(), "a login failed at the provider") {
		t.Errorf("the error is %v, and the log has %s", e.err, e.log.String())
	}
}

type transport func(*http.Request) (*http.Response, error)

func (f transport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestOptions(t *testing.T) {
	e := start(t, credentials, nil)
	e.options = social.Options{Scopes: []string{"email", "calendar"}, Params: url.Values{"prompt": {"select_account"}}}
	if q := e.begin(social.Google).Query(); q.Get("scope") != "openid email profile calendar" || q.Get("prompt") != "select_account" {
		t.Errorf("the login page has %v", q)
	}
	e.options = social.Options{Params: url.Values{"state": {"mine"}}}
	e.browser.HTTP("GET /auth/google").Status(500)
	if !strings.Contains(e.log.String(), "can't set state") {
		t.Errorf("the log has %s", e.log.String())
	}
}

func TestOnlyConfiguredProviders(t *testing.T) {
	e := start(t, nil, nil)
	e.browser.HTTP("GET /auth/google").Status(404).Code("not_found")
	if !strings.Contains(e.log.String(), "set SOCIAL_GOOGLE_CLIENT_ID and SOCIAL_GOOGLE_CLIENT_SECRET") {
		t.Errorf("the log has %s", e.log.String())
	}
	e.callback(social.Google, "").Status(404)
	if !errors.Is(e.err, social.ErrNotConfigured) {
		t.Errorf("the error is %v", e.err)
	}
	e.browser.HTTP("GET /auth/myspace").Status(404)
	e.callback("myspace", "").Status(404)
	if errors.Is(e.err, social.ErrNotConfigured) {
		t.Error("an unknown provider is only not configured")
	}
}

func TestLoginNeedsASession(t *testing.T) {
	e := start(t, credentials, nil)
	e.client.CLI("login", "google").Category(core.CategoryInternal)
	if !strings.Contains(e.log.String(), session.ErrNoSession.Error()) {
		t.Errorf("the log has %s", e.log.String())
	}
}

func gitlab(url string) social.OAuth2 {
	return social.OAuth2{
		AuthorizeURL: url + "/oauth/authorize?theme=dark", TokenURL: url + "/oauth/token", ClientID: "ours",
		Scopes: []string{"openid"}, RedirectURI: "/login/gitlab?team=1", User: social.UserInfo(url + "/oauth/userinfo"),
	}
}

func TestAddedProvider(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /oauth/token", func(w http.ResponseWriter, r *http.Request) {
		if r.PostFormValue("client_id") != "ours" || r.PostForm.Has("client_secret") {
			t.Errorf("the token request has %v", r.PostForm)
		}
		_, _ = io.WriteString(w, `{"access_token":"hush-access"}`)
	})
	userInfo := `{"sub":"7","preferred_username":"eva","email":"eva@example.com","email_verified":"true"}`
	mux.HandleFunc("GET /oauth/userinfo", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, userInfo) })
	server := httptest.NewServer(mux)
	defer server.Close()
	e := start(t, nil, func(c *social.Config) { c.Providers = map[social.Provider]social.OAuth2{"gitlab": gitlab(server.URL)} })

	q := e.begin("gitlab").Query()
	if q.Get("theme") != "dark" || q.Get("redirect_uri") != "http://localhost:8080/login/gitlab?team=1" || q.Has("nonce") {
		t.Errorf("the login page has %v", q)
	}
	e.login("gitlab").OK()
	if got := e.profile; got.Provider != "gitlab" || got.ID != "7" || got.Nickname != "eva" || got.VerifiedEmail() != "eva@example.com" {
		t.Errorf("the profile is %+v", got)
	}
	userInfo = `{"name":"Nobody"}`
	e.login("gitlab").Status(502)

	// The error of an app's own User function is logged, without the token.
	for name, user := range map[string]func(token social.Token) error{
		"in the URL": func(token social.Token) error {
			_, err := http.Get("http://127.0.0.1:1/me?access_token=" + token.Access)
			return fmt.Errorf("me: %w", err)
		},
		"in the text": func(token social.Token) error {
			return errors.New("connection refused for " + token.Access + " of eva@example.com")
		},
	} {
		e := start(t, nil, func(c *social.Config) {
			p := gitlab(server.URL)
			p.User = func(_ context.Context, token social.Token) (*social.Profile, error) { return nil, user(token) }
			c.Providers = map[social.Provider]social.OAuth2{"gitlab": p}
		})
		e.login("gitlab").Status(502)
		if got := e.log.String(); !strings.Contains(got, "connection refused") || strings.Contains(got, "hush") || strings.Contains(got, "@") {
			t.Errorf("%s: the log has %s", name, got)
		}
	}
}

func TestConfiguration(t *testing.T) {
	for _, tt := range []struct {
		name      string
		vars      map[string]string
		configure func(*social.Config)
		want      string // in the error, or ""
	}{
		{"local", map[string]string{"SOCIAL_DRIVER": "local", "APP_ENV": "local"}, nil, ""},
		{"local in tests", map[string]string{"SOCIAL_DRIVER": "local", "APP_ENV": "testing"}, nil, ""},
		{"local in production", map[string]string{"SOCIAL_DRIVER": "local", "APP_ENV": "production"}, nil, "SOCIAL_DRIVER=local"},
		{"local in staging", map[string]string{"SOCIAL_DRIVER": "local", "APP_ENV": "staging"}, nil, "SOCIAL_DRIVER=local"},
		{"local without APP_ENV", map[string]string{"SOCIAL_DRIVER": "local"}, nil, "SOCIAL_DRIVER=local"},
		{"unknown driver", map[string]string{"SOCIAL_DRIVER": "secret-name"}, nil, "SOCIAL_DRIVER is unknown"},
		{"redirect", map[string]string{"SOCIAL_GITHUB_REDIRECT_URI": "ftp://secret-name"}, nil, "SOCIAL_GITHUB_REDIRECT_URI"},
		{"GitHub", map[string]string{"SOCIAL_GITHUB_URL": "secret-name"}, nil, "SOCIAL_GITHUB_URL"},
		{"no secret", map[string]string{"SOCIAL_GOOGLE_CLIENT_ID": "secret-name"}, nil, "SOCIAL_GOOGLE_CLIENT_ID and SOCIAL_GOOGLE_CLIENT_SECRET go together"},
		{"no ID", map[string]string{"SOCIAL_MICROSOFT_CLIENT_SECRET": "secret-name"}, nil, "SOCIAL_MICROSOFT_CLIENT_ID and SOCIAL_MICROSOFT_CLIENT_SECRET go together"},
		{"added provider", nil, func(c *social.Config) {
			c.Providers = map[social.Provider]social.OAuth2{"GitLab/": {RedirectURI: "secret-name"}}
		}, "User function"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, err := origo.New(options(&env{}, tt.vars, tt.configure))
			if tt.want == "" && err != nil || tt.want != "" && (err == nil || !strings.Contains(err.Error(), tt.want) || strings.Contains(err.Error(), "secret-name")) {
				t.Errorf("origo.New = %v, want %q", err, tt.want)
			}
		})
	}
}

func TestDeployCheck(t *testing.T) {
	provider := func(url string) func(*social.Config) {
		return func(c *social.Config) { c.Providers = map[social.Provider]social.OAuth2{"gitlab": gitlab(url)} }
	}
	for _, tt := range []struct {
		name, github string
		configure    func(*social.Config)
		want         []string
	}{
		{"https", "https://git.example.com", provider("https://gitlab.example.com"), nil},
		{"GitHub", "http://git.example.com", nil, []string{"SOCIAL_GITHUB_URL is http://"}},
		{"added provider", "", provider("http://gitlab.example.com"), []string{`the provider "gitlab"`}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var stdout, stderr strings.Builder
			origo.Builtin(options(&env{}, map[string]string{"SOCIAL_GITHUB_URL": tt.github}, tt.configure), []string{"deploy:check"}, &stdout, &stderr)
			got := stdout.String() + stderr.String()
			if len(tt.want) == 0 && strings.Contains(got, "travel unencrypted") {
				t.Errorf("deploy:check has %s", got)
			}
			for _, want := range tt.want {
				if !strings.Contains(got, want) {
					t.Errorf("deploy:check has %s, want %s", got, want)
				}
			}
		})
	}
}

func TestLocalPage(t *testing.T) {
	e := start(t, map[string]string{"SOCIAL_DRIVER": "local", "APP_ENV": "local"}, nil)
	page := e.begin(social.GitHub)
	if page.Host != "localhost:8080" {
		t.Fatalf("the login page is %s", page)
	}
	r := e.browser.HTTP("GET "+page.RequestURI()).OK().Header("Content-Type", "text/html; charset=utf-8")
	if !strings.Contains(string(r.Body), "Log in with GitHub") {
		t.Errorf("the page is %s", r.Body)
	}
	submit := func(page *url.URL, form url.Values) string {
		t.Helper()
		r := e.browser.HTTP("POST "+page.RequestURI(), origotest.Body([]byte(form.Encode())), origotest.ContentType("application/x-www-form-urlencoded"),
			origotest.Header("Sec-Fetch-Site", "same-origin")).Status(303)
		return strings.TrimPrefix(r.Headers.Get("Location"), "http://localhost:8080")
	}
	form := url.Values{"name": {"Eva"}, "email": {"Eva@example.com"}, "verified": {"1"}}
	back := submit(page, form)
	e.browser.HTTP("GET " + back).OK()
	first := *e.profile
	if first.Provider != social.GitHub || first.ID == "" || first.Name != "Eva" || first.VerifiedEmail() != "Eva@example.com" {
		t.Errorf("the profile is %+v", first)
	}
	e.browser.HTTP("GET " + back).Status(403).Code("login_expired")

	// The same address is the same account, and the address may be unverified.
	e.browser.HTTP("GET " + submit(e.begin(social.GitHub), url.Values{"email": {"eva@example.com"}})).OK()
	if e.profile.ID != first.ID || e.profile.VerifiedEmail() != "" {
		t.Errorf("the profile is %+v", e.profile)
	}
	e.browser.HTTP("GET " + submit(e.begin(social.GitHub), url.Values{"cancel": {"1"}})).Status(403).Code("login_canceled")

	// PKCE: a code belongs to the login it was made for.
	other, _ := url.Parse(submit(e.begin(social.GitHub), form))
	state := e.begin(social.GitHub).Query().Get("state")
	e.callback(social.GitHub, url.Values{"code": {other.Query().Get("code")}, "state": {state}}.Encode()).Status(502)
	e.callback(social.GitHub, "code=nonsense&state="+e.begin(social.GitHub).Query().Get("state")).Status(502)

	e.browser.HTTP("GET /_social/github").Status(400)
	e.browser.HTTP("GET /_social/github?state=a&code_challenge=b&redirect_uri=javascript:alert(1)").Status(400)
	e.browser.HTTP("PUT " + page.RequestURI()).Status(405)
	e.browser.HTTP("GET /auth/myspace").Status(404)

	// Only this driver has the page.
	start(t, credentials, nil).browser.HTTP("GET " + page.RequestURI()).Status(404)
}
