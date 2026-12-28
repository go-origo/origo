// Package socialtest helps to test apps that use origo/auth/social without a provider.
//
// Isolate makes every login end at once, with the profile the test chose:
//
//	o, fake := socialtest.Isolate(bootstrap.Options())
//	fake.Login(social.GitHub, social.Profile{ID: "42", Name: "Eva", Email: "eva@example.com", EmailVerified: true})
//	b := sessiontest.NewBrowser(origotest.New(t, o))
//
//	callback := b.HTTP("GET /auth/github").Status(302).Headers.Get("Location")
//	b.HTTP("GET " + strings.TrimPrefix(callback, "http://localhost:8080")).Status(302)
//	b.HTTP("GET /me").OK().JSON("name", "Eva")
//
// Run checks a provider of social.Config.Providers.
package socialtest

import (
	"bytes"
	"cmp"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/go-origo/origo"

	"github.com/go-origo/origo/auth/social"
	"github.com/go-origo/origo/auth/social/internal/testhook"
)

// Fake answers for the providers of one app. It is safe for concurrent use.
type Fake struct {
	mu     sync.Mutex
	logins map[social.Provider]social.Profile
	denied map[social.Provider]bool
}

// Isolate returns o with a Fake instead of its providers, which then need no credentials.
// social.Redirect leads straight to the callback URL of the app, and social.User still
// checks the state in the session, so a test follows the login with one browser, as
// sessiontest.Browser is.
func Isolate[S any](o origo.Options[S]) (origo.Options[S], *Fake) {
	f := &Fake{logins: map[social.Provider]social.Profile{}, denied: map[social.Provider]bool{}}
	configure := o.Configure
	o.Configure = func(cfg *origo.Config, env *origo.Env) {
		if configure != nil {
			configure(cfg, env)
		}
		testhook.Fake(origo.Section[social.Config](cfg), f.answer)
	}
	return o, f
}

// Login makes the next logins with provider end as profile. User fills Profile.Provider.
func (f *Fake) Login(provider social.Provider, profile social.Profile) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.logins[provider] = profile
	delete(f.denied, provider)
}

// Deny makes the next logins with provider end as if the user canceled: social.User
// returns social.ErrDenied.
func (f *Fake) Deny(provider social.Provider) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.denied[provider] = true
}

func (f *Fake) answer(name string) (any, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	provider := social.Provider(name)
	if f.denied[provider] {
		return nil, social.ErrDenied
	}
	profile, ok := f.logins[provider]
	if !ok {
		return nil, fmt.Errorf("socialtest: call Login or Deny for %q before the login", name)
	}
	return &profile, nil
}

// Run checks a provider of social.Config.Providers against a server of its own, without an
// account. newProvider returns the provider with all its addresses under url instead of the
// real one. api has the JSON the real API answers with, by path, for the requests of
// OAuth2.User. want is the profile of a login; Provider and Token are not compared, and Raw
// only if want has it.
//
//	func GitLab(url string) social.OAuth2 { ... }
//
//	socialtest.Run(t, GitLab, map[string]string{
//		"/oauth/userinfo": `{"sub": "42", "name": "Eva", "email": "eva@example.com", "email_verified": true}`,
//	}, social.Profile{ID: "42", Name: "Eva", Email: "eva@example.com", EmailVerified: true})
//
// It checks that the profile is the expected one, that the API is called with the token of
// the user, and that a login never succeeds with a verified address while the API fails or
// has nobody to show.
func Run(t *testing.T, newProvider func(url string) social.OAuth2, api map[string]string, want social.Profile) {
	t.Helper()
	paths := slices.Sorted(maps.Keys(api))
	if len(paths) == 0 {
		t.Fatal("socialtest.Run: api is empty")
	}
	t.Run("login", func(t *testing.T) {
		got, err := login(t, newProvider, api)
		if err != nil {
			t.Fatalf("the login failed: %v", err)
		}
		if got.Token.Access != accessToken {
			t.Error("the profile has not the token of the login")
		}
		if want.Raw != nil {
			raw, _ := json.Marshal(got.Raw, json.Deterministic(true))
			wantRaw, _ := json.Marshal(want.Raw, json.Deterministic(true))
			if !bytes.Equal(raw, wantRaw) {
				t.Errorf("Raw = %s, want %s", raw, wantRaw)
			}
		}
		if a, b := compared(*got), compared(want); a != b {
			t.Errorf("the profile is %+v, want %+v", a, b)
		}
	})
	for _, path := range paths {
		for name, answer := range map[string]string{"fails": "", "is empty": "{}"} {
			t.Run(path+" "+name, func(t *testing.T) {
				broken := maps.Clone(api)
				broken[path] = answer
				got, err := login(t, newProvider, broken)
				if err == nil && got.VerifiedEmail() != "" {
					t.Errorf("somebody logged in with a verified address: %s", got.ID)
				}
				if _, ok := errors.AsType[*social.ProviderError](err); err != nil && !ok {
					t.Errorf("the error is %v, want a *social.ProviderError", err)
				}
			})
		}
	}
}

// identity is a Profile that == compares.
type identity struct {
	ID, Name, Nickname, Email, Avatar string
	EmailVerified                     bool
}

func compared(p social.Profile) identity {
	return identity{ID: p.ID, Name: p.Name, Nickname: p.Nickname, Email: p.Email, Avatar: p.Avatar, EmailVerified: p.EmailVerified}
}

const (
	callbackURL = "http://localhost:8080/auth/custom/callback"
	accessToken = "socialtest-access-token"
)

// login logs in at a server that answers with api, an empty answer being a failure.
func login(t *testing.T, newProvider func(url string) social.OAuth2, api map[string]string) (*social.Profile, error) {
	t.Helper()
	var provider social.OAuth2
	var asked url.Values // by the login page
	mux := http.NewServeMux()
	server := httptest.NewServer(mux)
	defer server.Close()
	provider = newProvider(server.URL)
	provider.ClientID = cmp.Or(provider.ClientID, "socialtest-client")
	for _, address := range []string{provider.AuthorizeURL, provider.TokenURL} {
		if !strings.HasPrefix(address, server.URL+"/") {
			t.Fatalf("newProvider must build every address from its url: %q does not", address)
		}
	}
	token, err := url.Parse(provider.TokenURL)
	if err != nil {
		t.Fatal(err)
	}
	mux.HandleFunc("POST "+token.Path, func(w http.ResponseWriter, r *http.Request) {
		sum := sha256.Sum256([]byte(r.PostFormValue("code_verifier")))
		for name, want := range map[string]string{
			"grant_type": "authorization_code", "code": "socialtest-code", "redirect_uri": callbackURL,
			"client_id": provider.ClientID, "client_secret": provider.ClientSecret,
		} {
			if got := r.PostFormValue(name); got != want {
				t.Errorf("the token request has %s = %q, want %q", name, got, want)
			}
		}
		if base64.RawURLEncoding.EncodeToString(sum[:]) != asked.Get("code_challenge") {
			t.Error("the token request has not the code_verifier of the login page")
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"access_token":"`+accessToken+`","token_type":"bearer","expires_in":3600}`)
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		answer, ok := api[r.URL.Path]
		switch {
		case !ok:
			t.Errorf("the provider asked for %s, which api does not have", r.URL.Path)
			http.NotFound(w, r)
		case !strings.HasSuffix(r.Header.Get("Authorization"), " "+accessToken):
			t.Errorf("the request for %s has not the token in Authorization", r.URL.Path)
			w.WriteHeader(http.StatusUnauthorized)
		case answer == "":
			w.WriteHeader(http.StatusInternalServerError)
		default:
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, answer)
		}
	})
	got, err := testhook.Login(t.Context(), provider, callbackURL, func(authorizeURL string) string {
		u, err := url.Parse(authorizeURL)
		if err != nil {
			t.Fatal(err)
		}
		asked = u.Query()
		return "socialtest-code"
	})
	if err != nil {
		return nil, err
	}
	return got.(*social.Profile), nil
}
