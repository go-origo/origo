package social

import (
	"context"
	"encoding/base64"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/go-origo/origo/core"
)

var openIDScopes = []string{"openid", "email", "profile"}

// flow returns the logins of provider, and whether there is such a provider.
func (c *Config) flow(provider Provider) (*flow, bool) {
	if added, ok := c.Providers[provider]; ok {
		return added.flow(provider), true
	}
	f := &flow{provider: provider}
	switch provider {
	case Google:
		f.client, f.scopes, f.nonce, f.user = c.Google, openIDScopes, true, f.google
		f.authorize = "https://accounts.google.com/o/oauth2/v2/auth"
		f.token = "https://oauth2.googleapis.com/token"
	case GitHub:
		// GitHub Enterprise Server has its API under /api/v3.
		site, api := "https://github.com", "https://api.github.com"
		if c.GitHubURL != "" {
			site = strings.TrimRight(c.GitHubURL, "/")
			api = site + "/api/v3"
		}
		f.client, f.scopes = c.GitHub, []string{"read:user", "user:email"}
		f.authorize, f.token = site+"/login/oauth/authorize", site+"/login/oauth/access_token"
		f.user = func(ctx context.Context, _ pendingLogin, issued *tokens) (*Profile, error) {
			return github(ctx, api, issued)
		}
	case Microsoft:
		tenant := "https://login.microsoftonline.com/" + url.PathEscape(c.MicrosoftTenant)
		f.client, f.scopes, f.nonce, f.user = c.Microsoft, openIDScopes, true, f.microsoft
		f.authorize, f.token = tenant+"/oauth2/v2.0/authorize", tenant+"/oauth2/v2.0/token"
	default:
		return nil, false
	}
	if f.client.ClientID == "" || f.client.ClientSecret == "" {
		prefix := "SOCIAL_" + provider.variable()
		f.missing = fmt.Sprintf("set %s_CLIENT_ID and %s_CLIENT_SECRET to log in with %s", prefix, prefix, provider.label())
	}
	return f, true
}

func (f *flow) google(ctx context.Context, login pendingLogin, issued *tokens) (*Profile, error) {
	claims, err := f.claims(ctx, login, issued)
	if err != nil {
		return nil, err
	}
	if issuer := text(claims, "iss"); issuer != "https://accounts.google.com" && issuer != "accounts.google.com" {
		return nil, f.untrusted("iss")
	}
	id := text(claims, "sub")
	if id == "" {
		return nil, f.untrusted("sub")
	}
	email := text(claims, "email")
	return &Profile{
		ID:            id,
		Name:          text(claims, "name"),
		Email:         email,
		EmailVerified: email != "" && claims["email_verified"] == true,
		Avatar:        text(claims, "picture"),
		Raw:           claims,
	}, nil
}

// consumers is the tenant of the personal accounts. Microsoft counts the address of one as
// verified in its definition of xms_edov:
// https://learn.microsoft.com/en-us/entra/identity-platform/optional-claims-reference
const consumers = "9188040d-6c67-4c5b-b112-36a304b66dad"

func (f *flow) microsoft(ctx context.Context, login pendingLogin, issued *tokens) (*Profile, error) {
	claims, err := f.claims(ctx, login, issued)
	if err != nil {
		return nil, err
	}
	tenant := text(claims, "tid")
	if tenant == "" {
		return nil, f.untrusted("tid")
	}
	if text(claims, "iss") != "https://login.microsoftonline.com/"+tenant+"/v2.0" {
		return nil, f.untrusted("iss")
	}
	id := text(claims, "oid")
	if id == "" {
		return nil, f.untrusted("oid")
	}
	// The administrator of a work or school account chooses its address, so it counts only
	// with this optional claim, which says that they own the domain.
	owner := claims["xms_edov"]
	email := text(claims, "email")
	return &Profile{
		ID:            id,
		Name:          text(claims, "name"),
		Email:         email,
		EmailVerified: email != "" && (tenant == consumers || owner == true || owner == "1" || owner == "true"),
		Raw:           claims,
	}, nil
}

// claims returns the claims of the ID token. It came straight from the token endpoint over
// TLS, so OpenID Connect Core 3.1.3.7 lets a client skip the check of its signature.
func (f *flow) claims(ctx context.Context, login pendingLogin, issued *tokens) (map[string]any, error) {
	var claims map[string]any
	parts := strings.Split(issued.IDToken, ".")
	if len(parts) == 3 {
		if payload, err := base64.RawURLEncoding.DecodeString(parts[1]); err == nil {
			_ = json.Unmarshal(payload, &claims)
		}
	}
	if claims == nil {
		return nil, providerError(f.provider, "the answer of %s has no valid ID token", f.provider.label())
	}
	ours := claims["aud"] == f.client.ClientID
	if several, ok := claims["aud"].([]any); ok {
		ours = slices.Contains(several, any(f.client.ClientID))
	}
	if !ours {
		return nil, f.untrusted("aud")
	}
	if expires, _ := claims["exp"].(float64); !core.Now(ctx).Before(time.Unix(int64(expires), 0)) {
		return nil, f.untrusted("exp")
	}
	if text(claims, "nonce") != login.Nonce {
		return nil, f.untrusted("nonce")
	}
	return claims, nil
}

func (f *flow) untrusted(claim string) error {
	return providerError(f.provider, "the ID token of %s has a missing or unexpected %s", f.provider.label(), claim)
}

func github(ctx context.Context, api string, issued *tokens) (*Profile, error) {
	header := http.Header{
		"Authorization": {"Bearer " + issued.AccessToken},
		"Accept":        {"application/vnd.github+json"},
		"User-Agent":    {userAgent(ctx)},
	}
	var raw map[string]any
	if err := getJSON(ctx, api+"/user", header, &raw); err != nil {
		return nil, providerError(GitHub, "couldn't fetch the GitHub profile: %v", err)
	}
	id, ok := raw["id"].(float64)
	if !ok {
		return nil, providerError(GitHub, "the GitHub profile has no ID")
	}
	profile := &Profile{
		ID:       strconv.FormatFloat(id, 'f', -1, 64),
		Name:     text(raw, "name"),
		Nickname: text(raw, "login"),
		Email:    text(raw, "email"),
		Avatar:   text(raw, "avatar_url"),
		Raw:      raw,
	}
	// Only this answer says which address GitHub verified. Without it the public one of the
	// profile stays unverified.
	var emails []struct {
		Email    string `json:"email"`
		Primary  bool   `json:"primary"`
		Verified bool   `json:"verified"`
	}
	if getJSON(ctx, api+"/user/emails", header, &emails) == nil {
		for _, e := range emails {
			if e.Primary {
				profile.Email, profile.EmailVerified = e.Email, e.Verified && e.Email != ""
			}
		}
	}
	return profile, nil
}
