package social

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/go-origo/origo"

	"github.com/go-origo/origo/auth/social/internal/testhook"
)

// Local is the Config.Driver that needs no account at a provider: every login leads to a
// page of the app that asks who logs in.
const Local = "local"

// Client holds the credentials of the app at a provider.
type Client struct {
	// ClientID is the public identifier.
	ClientID string
	// ClientSecret is the secret that goes with it.
	ClientSecret string
	// RedirectURI is the callback URL registered with the provider, or a path of this app.
	// By default it is APP_URL/auth/<provider>/callback.
	RedirectURI string
}

// Config is the configuration of the module. The environment sets all of it but
// Providers, which goes in bootstrap with origo.Section[social.Config](cfg).
type Config struct {
	// Driver is empty for the real providers, or Local (SOCIAL_DRIVER).
	Driver string
	// Google is set by SOCIAL_GOOGLE_CLIENT_ID, SOCIAL_GOOGLE_CLIENT_SECRET and
	// SOCIAL_GOOGLE_REDIRECT_URI.
	Google Client
	// GitHub is set by the same variables, with SOCIAL_GITHUB_.
	GitHub Client
	// GitHubURL is the address of a GitHub Enterprise Server (SOCIAL_GITHUB_URL), by
	// default https://github.com.
	GitHubURL string
	// Microsoft is set by the same variables, with SOCIAL_MICROSOFT_.
	Microsoft Client
	// MicrosoftTenant is who may log in with Microsoft (SOCIAL_MICROSOFT_TENANT): common,
	// the default, for everybody, organizations for work and school accounts, consumers for
	// personal ones, or the ID of one organization.
	MicrosoftTenant string
	// Providers adds providers, or replaces the built-in ones. A name has lowercase
	// letters, digits, "-" and "_".
	//
	//	origo.Section[social.Config](cfg).Providers = map[social.Provider]social.OAuth2{
	//		"gitlab": {
	//			AuthorizeURL: "https://gitlab.com/oauth/authorize",
	//			TokenURL:     "https://gitlab.com/oauth/token",
	//			ClientID:     env.String("SOCIAL_GITLAB_CLIENT_ID", ""),
	//			ClientSecret: env.String("SOCIAL_GITLAB_CLIENT_SECRET", ""),
	//			Scopes:       []string{"openid", "profile", "email"},
	//			User:         social.UserInfo("https://gitlab.com/oauth/userinfo"),
	//		},
	//	}
	Providers map[Provider]OAuth2

	env   string                                  // APP_ENV
	login func(provider string) (*Profile, error) // of socialtest, instead of Driver
}

var module = origo.Register(origo.Module[Config, *Config]{
	Name:    "social",
	Default: Config{MicrosoftTenant: "common"},
	Env: func(c *Config, env *origo.Env) {
		c.Driver = env.String("DRIVER", c.Driver)
		for i, client := range []*Client{&c.Google, &c.GitHub, &c.Microsoft} {
			name := builtins[i].variable()
			client.ClientID = env.String(name+"_CLIENT_ID", client.ClientID)
			client.ClientSecret = env.String(name+"_CLIENT_SECRET", client.ClientSecret)
			client.RedirectURI = env.String(name+"_REDIRECT_URI", client.RedirectURI)
		}
		c.GitHubURL = env.String("GITHUB_URL", c.GitHubURL)
		c.MicrosoftTenant = env.String("MICROSOFT_TENANT", c.MicrosoftTenant)
	},
	Defaults: func(c *Config, app origo.AppConfig) { c.env = app.Env },
	Validate: validate,
	Deploy:   deploy,
	Start:    func(c Config) (*Config, error) { return &c, nil },
	Middleware: func(c *Config) func(http.Handler) http.Handler {
		if c.Driver != Local {
			return nil
		}
		return localPages
	},
	Describe: describe,
})

func init() {
	testhook.Fake = func(cfg any, login func(provider string) (any, error)) {
		c := cfg.(*Config)
		c.Driver = ""
		c.login = func(provider string) (*Profile, error) {
			profile, err := login(provider)
			if err != nil {
				return nil, err
			}
			return profile.(*Profile), nil
		}
	}
}

func validate(c Config) error {
	var errs []error
	add := func(format string, args ...any) { errs = append(errs, fmt.Errorf(format, args...)) }
	switch {
	case c.Driver != "" && c.Driver != Local:
		add("SOCIAL_DRIVER is unknown: use local, or leave it empty for the real providers")
	case c.Driver == Local && c.env != "local" && c.env != "testing":
		add("SOCIAL_DRIVER=local lets anybody log in as anybody: it needs APP_ENV=local or APP_ENV=testing")
	}
	for i, client := range []Client{c.Google, c.GitHub, c.Microsoft} {
		if (client.ClientID == "") != (client.ClientSecret == "") {
			name := builtins[i].variable()
			add("SOCIAL_%s_CLIENT_ID and SOCIAL_%s_CLIENT_SECRET go together: set both, or none to leave the provider out", name, name)
		}
		if !validRedirectURI(client.RedirectURI) {
			add("SOCIAL_%s_REDIRECT_URI must be a path, such as /auth/callback, or an absolute http or https URL", builtins[i].variable())
		}
	}
	if c.GitHubURL != "" && !validURL(c.GitHubURL) {
		add("SOCIAL_GITHUB_URL must be an absolute http or https URL, such as https://github.example.com")
	}
	for _, name := range slices.Sorted(maps.Keys(c.Providers)) {
		p := c.Providers[name]
		if !validName(name) {
			add("the name of the provider %q in Config.Providers must have lowercase letters, digits, - and _ only", name)
		}
		if !validURL(p.AuthorizeURL) || !validURL(p.TokenURL) {
			add("AuthorizeURL and TokenURL of the provider %q must be absolute http or https URLs", name)
		}
		if !validRedirectURI(p.RedirectURI) {
			add("RedirectURI of the provider %q must be a path or an absolute http or https URL", name)
		}
		if p.User == nil {
			add("the provider %q has no User function: use UserInfo for an OpenID Connect one", name)
		}
	}
	return errors.Join(errs...)
}

// deploy warns about the addresses that get the client secret, the code and the tokens.
func deploy(c Config) []string {
	var problems []string
	if strings.HasPrefix(c.GitHubURL, "http://") {
		problems = append(problems, "SOCIAL_GITHUB_URL is http://, so the client secret and the tokens travel unencrypted: use https://")
	}
	for _, name := range slices.Sorted(maps.Keys(c.Providers)) {
		p := c.Providers[name]
		if strings.HasPrefix(p.AuthorizeURL, "http://") || strings.HasPrefix(p.TokenURL, "http://") {
			problems = append(problems, fmt.Sprintf("the provider %q in Config.Providers has an http:// URL, so its client secret and tokens travel unencrypted: use https://", name))
		}
	}
	return problems
}

func validName(p Provider) bool {
	return p != "" && !strings.ContainsFunc(string(p), func(r rune) bool {
		return (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '-' && r != '_'
	})
}

func validURL(s string) bool {
	u, err := url.Parse(s)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Hostname() != "" && u.User == nil
}

func validRedirectURI(s string) bool { return s == "" || strings.HasPrefix(s, "/") || validURL(s) }

func describe(c *Config) string {
	if c.Driver == Local {
		return "local login page"
	}
	var names []string
	for _, p := range slices.Concat(builtins, slices.Collect(maps.Keys(c.Providers))) {
		if f, _ := c.flow(p); f.configured() {
			names = append(names, string(p))
		}
	}
	slices.Sort(names)
	return cmp.Or(strings.Join(slices.Compact(names), ", "), "no provider")
}

// backend is where the logins of a provider happen: at the provider, on the page of Local,
// or in a test.
type backend interface {
	// authorizeURL returns where the browser goes to log in.
	authorizeURL(login pendingLogin, options Options) (string, error)
	// profile returns who logged in, for the code that came back.
	profile(ctx context.Context, login pendingLogin, code string) (*Profile, error)
}

func backendOf(ctx context.Context, provider Provider) (backend, Client, error) {
	c, err := module.From(ctx)
	if err != nil {
		return nil, Client{}, err
	}
	f, ok := c.flow(provider)
	switch {
	case !ok:
		return nil, Client{}, errUnknown
	case c.login != nil:
		return fake{provider, c.login}, f.client, nil
	case c.Driver == Local:
		page, err := origo.URL(ctx, localPath+string(provider))
		return local{provider, page}, f.client, err
	case !f.configured():
		slog.WarnContext(ctx, "social: "+f.missing)
		return nil, Client{}, ErrNotConfigured
	}
	return f, f.client, nil
}
