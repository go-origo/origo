package social

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"html/template"
	"net/http"
	"net/url"
	"strings"
)

// localPath is where the login pages of Local are, one per provider. The app has no route
// for them: the middleware of the module answers.
const localPath = "/_social/"

// local logs in on a page of the app itself.
type local struct {
	provider Provider
	page     string
}

func (l local) authorizeURL(login pendingLogin, _ Options) (string, error) {
	return withQuery(l.page, url.Values{
		"redirect_uri": {login.CallbackURL}, "state": {login.State}, "code_challenge": {challenge(login.Verifier)},
	})
}

func (l local) profile(_ context.Context, login pendingLogin, code string) (*Profile, error) {
	return readCode(l.provider, login, code)
}

// fake is Local without a page: login answers at once.
type fake struct {
	provider Provider
	login    func(provider string) (*Profile, error)
}

func (f fake) authorizeURL(login pendingLogin, _ Options) (string, error) {
	profile, err := f.login(string(f.provider))
	switch {
	case errors.Is(err, ErrDenied):
		return callbackWith(login.CallbackURL, login.State, url.Values{"error": {"access_denied"}})
	case err != nil:
		return "", err
	}
	code, err := newCode(profile, challenge(login.Verifier))
	if err != nil {
		return "", err
	}
	return callbackWith(login.CallbackURL, login.State, url.Values{"code": {code}})
}

func (f fake) profile(_ context.Context, login pendingLogin, code string) (*Profile, error) {
	return readCode(f.provider, login, code)
}

// grant is what a code of Local and of socialtest holds. Nothing signs it, since anybody
// can log in as anybody there.
type grant struct {
	Profile   *Profile       `json:"profile"`
	Token     Token          `json:"token"`
	Raw       map[string]any `json:"raw"`
	Challenge string         `json:"challenge"`
}

func newCode(profile *Profile, challenge string) (string, error) {
	raw, err := json.Marshal(grant{Profile: profile, Token: profile.Token, Raw: profile.Raw, Challenge: challenge})
	return base64.RawURLEncoding.EncodeToString(raw), err
}

func readCode(provider Provider, login pendingLogin, code string) (*Profile, error) {
	var g grant
	raw, err := base64.RawURLEncoding.DecodeString(code)
	if err != nil || json.Unmarshal(raw, &g) != nil || g.Profile == nil || g.Challenge != challenge(login.Verifier) {
		return nil, providerError(provider, "the code is not of this login")
	}
	g.Profile.Token, g.Profile.Raw = g.Token, g.Raw
	return g.Profile, nil
}

func callbackWith(callbackURL, state string, answer url.Values) (string, error) {
	answer.Set("state", state)
	return withQuery(callbackURL, answer)
}

// withQuery adds values to the query of address.
func withQuery(address string, values url.Values) (string, error) {
	if !validURL(address) {
		return "", errors.New("social: the callback URL must be an absolute http or https URL")
	}
	u, err := url.Parse(address)
	if err != nil {
		return "", err
	}
	query := u.Query()
	for name, v := range values {
		query[name] = v
	}
	u.RawQuery = query.Encode()
	return u.String(), nil
}

// localPages answers for the login pages of Local.
func localPages(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// APP_URL may have a path, with or without a proxy that removes it.
		_, name, ok := strings.Cut(r.URL.Path, localPath)
		if !ok {
			next.ServeHTTP(w, r)
			return
		}
		localPage(w, r, Provider(name))
	})
}

func localPage(w http.ResponseWriter, r *http.Request, provider Provider) {
	query := r.URL.Query()
	callback, state, proof := query.Get("redirect_uri"), query.Get("state"), query.Get("code_challenge")
	if state == "" || proof == "" || !validURL(callback) {
		http.Error(w, "Start the login at the route of the app that calls social.Redirect.", http.StatusBadRequest)
		return
	}
	h := w.Header()
	h.Set("Cache-Control", "no-store")
	switch r.Method {
	case http.MethodGet, http.MethodHead:
		h.Set("Content-Type", "text/html; charset=utf-8")
		h.Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; base-uri 'none'; frame-ancestors 'none'")
		// Most work accounts of Microsoft have no verified address: do not hide that.
		_ = page.Execute(w, map[string]any{"Provider": provider.label(), "Verified": provider != Microsoft})
	case http.MethodPost:
		r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
		answer := url.Values{"error": {"access_denied"}}
		if r.PostFormValue("cancel") == "" {
			email := strings.TrimSpace(r.PostFormValue("email"))
			if email == "" {
				http.Error(w, "Enter an e-mail address.", http.StatusBadRequest)
				return
			}
			// The same address is the same account the next time.
			id := sha256.Sum256([]byte(strings.ToLower(email)))
			code, err := newCode(&Profile{
				ID:            "local-" + hex.EncodeToString(id[:8]),
				Name:          strings.TrimSpace(r.PostFormValue("name")),
				Email:         email,
				EmailVerified: r.PostFormValue("verified") != "",
			}, proof)
			if err != nil {
				http.Error(w, "The name and the e-mail address must be valid UTF-8.", http.StatusBadRequest)
				return
			}
			answer = url.Values{"code": {code}}
		}
		to, err := callbackWith(callback, state, answer)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		http.Redirect(w, r, to, http.StatusSeeOther) //nolint:gosec // G710: only on a developer's machine
	default:
		h.Set("Allow", "GET, HEAD, POST")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

var page = template.Must(template.New("login").Parse(`<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>Log in with {{.Provider}} (local)</title>
<style>
:root { color-scheme: light dark; }
body { font: 16px/1.5 system-ui, sans-serif; max-width: 22rem; margin: 4rem auto; padding: 0 1rem; }
h1 { font-size: 1.25rem; }
label { display: block; margin: 1rem 0; }
input:not([type=checkbox]) { display: block; box-sizing: border-box; width: 100%; padding: .5rem; font: inherit; }
button { padding: .5rem 1rem; font: inherit; }
</style>
</head>
<body>
<h1>Log in with {{.Provider}}</h1>
<p>This page stands in for {{.Provider}}, because of <code>SOCIAL_DRIVER=local</code>. Choose who you are.</p>
<form method="post">
<label>Name <input name="name" value="Local User" autofocus></label>
<label>E-mail <input name="email" type="email" value="user@example.com" required></label>
<label><input name="verified" type="checkbox" value="1"{{if .Verified}} checked{{end}}> {{.Provider}} verified the e-mail</label>
<button>Log in</button>
<button name="cancel" value="1" formnovalidate>Cancel</button>
</form>
</body>
</html>
`))
