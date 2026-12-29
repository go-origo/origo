package origo

import (
	"cmp"
	"context"
	"errors"
	"net/url"
	"strings"
	"testing"

	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/web"
)

// linkedConfig is a module whose default depends on the address of the app.
type linkedConfig struct{ Callback string }

var linkedModule = Register(Module[linkedConfig, linkedConfig]{
	Name:     "linked",
	Env:      func(c *linkedConfig, env *Env) { c.Callback = env.String("CALLBACK", c.Callback) },
	Defaults: func(c *linkedConfig, app AppConfig) { c.Callback = cmp.Or(c.Callback, app.URL+"/callback") },
	Validate: func(c linkedConfig) error {
		if c.Callback == "" || strings.Contains(c.Callback, "refused") {
			return errors.New("the callback is refused")
		}
		return nil
	},
	Start: func(c linkedConfig) (linkedConfig, error) { return c, nil },
})

func TestModuleDefaults(t *testing.T) {
	setURL := func(cfg *Config, _ *Env) { cfg.URL = "https://configured.example.com/" }
	for _, tc := range []struct {
		name      string
		env       map[string]string
		configure func(*Config, *Env)
		want      string
	}{
		{"default of the app", nil, nil, "http://localhost:8080/callback"},
		{"APP_URL", map[string]string{"APP_URL": "https://api.example.com"}, nil, "https://api.example.com/callback"},
		{"after Configure", map[string]string{"APP_URL": "https://api.example.com"}, setURL, "https://configured.example.com/callback"},
		{"the variable of the module wins", map[string]string{"LINKED_CALLBACK": "https://x.example.com/cb"}, setURL, "https://x.example.com/cb"},
		{"Section wins", nil, func(cfg *Config, _ *Env) { Section[linkedConfig](cfg).Callback = "https://y.example.com/cb" }, "https://y.example.com/cb"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, err := New(Options[core.App]{Env: NewEnv(tc.env), Configure: tc.configure})
			if err != nil {
				t.Fatal(err)
			}
			if got, err := linkedModule.Of(a); err != nil || got.Callback != tc.want {
				t.Fatalf("callback = %q, %v, want %q", got.Callback, err, tc.want)
			}
		})
	}
	_, err := New(Options[core.App]{Env: NewEnv(map[string]string{"APP_URL": "https://refused.example.com"})})
	if err == nil || !strings.Contains(err.Error(), "origo: linked: the callback is refused") {
		t.Fatalf("New = %v, want Validate to see what Defaults set", err)
	}
}

func TestAppURLs(t *testing.T) {
	for _, tc := range []struct {
		name          string
		http          *web.Config
		env           map[string]string
		url, frontend string
	}{
		{"no HTTP channel", nil, nil, "http://localhost:8080", "http://localhost:8080"},
		{"default address", &web.Config{}, nil, "http://localhost:8080", "http://localhost:8080"},
		{"address in the config", &web.Config{Addr: "127.0.0.1:9000"}, nil, "http://localhost:9000", "http://localhost:9000"},
		{"HTTP_ADDR", &web.Config{Addr: ":9000"}, map[string]string{"HTTP_ADDR": "0.0.0.0:3000"}, "http://localhost:3000", "http://localhost:3000"},
		{"port 80", &web.Config{Addr: ":80"}, nil, "http://localhost", "http://localhost"},
		{"a service name", &web.Config{Addr: ":http"}, nil, "http://localhost", "http://localhost"},
		{"a random port", &web.Config{Addr: "127.0.0.1:0"}, nil, "http://localhost", "http://localhost"},
		{"an address without a port", &web.Config{Addr: "localhost"}, nil, "http://localhost", "http://localhost"},
		{"APP_URL", &web.Config{}, map[string]string{"APP_URL": "https://api.example.com/v1/"}, "https://api.example.com/v1", "https://api.example.com/v1"},
		{"both", nil, map[string]string{"APP_URL": "https://api.example.com", "APP_FRONTEND_URL": "http://[::1]:5173//"}, "https://api.example.com", "http://[::1]:5173"},
		{"only the frontend", nil, map[string]string{"APP_FRONTEND_URL": "http://localhost:5173"}, "http://localhost:8080", "http://localhost:5173"},
		{"an empty variable", nil, map[string]string{"APP_URL": ""}, "http://localhost:8080", "http://localhost:8080"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var channels []core.Channel
			if tc.http != nil {
				channels = append(channels, web.New(*tc.http))
			}
			cfg, _, err := configure(Options[core.App]{Channels: channels, Env: NewEnv(tc.env)})
			if err != nil {
				t.Fatal(err)
			}
			if cfg.URL != tc.url || cfg.FrontendURL != tc.frontend {
				t.Fatalf("URL, FrontendURL = %q, %q, want %q, %q", cfg.URL, cfg.FrontendURL, tc.url, tc.frontend)
			}
		})
	}
}

func TestAppURLRefusals(t *testing.T) {
	const secret = "hunter2"
	for value, want := range map[string]string{
		"api.example.com/" + secret:             "must be an absolute http or https URL",
		"localhost:8080":                        "must be an absolute http or https URL",
		"//api.example.com":                     "must be an absolute http or https URL",
		"ftp://api.example.com":                 "must be an absolute http or https URL",
		"https://":                              "must be an absolute http or https URL",
		"https://:8080":                         "must be an absolute http or https URL",
		"https://api.example.com/\n" + secret:   "must be an absolute http or https URL",
		"https://me:" + secret + "@example.com": "must not have a user name",
		"https://example.com?key=" + secret:     "must not have a query",
		"https://example.com?":                  "must not have a query",
		"https://example.com/#" + secret:        "must not have a query or a fragment",
		"https://müller.example/" + secret:      "must have its host in ASCII",
		"https://m%C3%BCller.example":           "must have its host in ASCII",
	} {
		for _, name := range []string{"APP_URL", "APP_FRONTEND_URL"} {
			o := Options[core.App]{Env: NewEnv(map[string]string{"SHOP_" + name: value}), EnvPrefix: "SHOP_"}
			_, err := New(o)
			if err == nil || !strings.Contains(err.Error(), "origo: SHOP_"+name+" "+want) || strings.Contains(err.Error(), secret) {
				t.Errorf("%s=%q: New = %v, want %q without the value", name, value, err, want)
			}
			if _, code, out, _ := runBuiltin(t, o, "env:check"); code != 1 || !strings.Contains(out, want) || strings.Contains(out, secret) {
				t.Errorf("%s=%q: env:check = %d\n%s", name, value, code, out)
			}
		}
	}
}

var joinTests = []struct{ base, path, want string }{
	{"https://x.com", "", "https://x.com"},
	{"https://x.com", "/", "https://x.com/"},
	{"https://x.com", "/a", "https://x.com/a"},
	{"https://x.com", "a", "https://x.com/a"},
	{"https://x.com", "/a/", "https://x.com/a/"},
	{"https://x.com/base", "/a", "https://x.com/base/a"},
	{"https://x.com/base", "?q=1", "https://x.com/base?q=1"},
	{"https://x.com", "/a?b=2&a=1&a=", "https://x.com/a?b=2&a=1&a="},
	{"https://x.com", "/a?next=/b?c", "https://x.com/a?next=/b?c"},
	{"https://x.com", "/#/invoices/42", "https://x.com/#/invoices/42"},
	{"https://x.com", "/a b/é?q=ñ o", "https://x.com/a%20b/%C3%A9?q=%C3%B1%20o"},
	{"https://x.com", "/a%2Fb c?q=%26+1", "https://x.com/a%2Fb%20c?q=%26+1"},
	{"https://x.com", `/a"<b>\`, "https://x.com/a%22%3Cb%3E%5C"},
	{"https://x.com", "/100%", "https://x.com/100%25"},
	{"https://x.com", "/%2?q=%zz%%41", "https://x.com/%252?q=%25zz%25%41"},
	// None of these leaves the host.
	{"https://x.com", "//evil.com/a", "https://x.com/evil.com/a"},
	{"https://x.com", "https://evil.com", "https://x.com/https://evil.com"},
	{"https://x.com", "@evil.com", "https://x.com/@evil.com"},
	{"https://x.com", ".evil.com", "https://x.com/.evil.com"},
	{"https://x.com", `\\evil.com`, "https://x.com/%5C%5Cevil.com"},
}

func TestJoinURL(t *testing.T) {
	for _, tc := range joinTests {
		if got, err := joinURL(tc.base, tc.path); err != nil || got != tc.want {
			t.Errorf("joinURL(%q, %q) = %q, %v, want %q", tc.base, tc.path, got, err, tc.want)
		}
	}
	for _, path := range []string{"/hunter2\n", "/hunter2\x00", "/hunter2\x7f"} {
		if got, err := joinURL("https://x.com", path); err == nil || got != "" || strings.Contains(err.Error(), "hunter2") {
			t.Errorf("joinURL(%q) = %q, %v, want an error without the path", path, got, err)
		}
	}
}

func FuzzJoinURL(f *testing.F) {
	for _, tc := range joinTests {
		f.Add(tc.path)
	}
	f.Fuzz(func(t *testing.T, path string) {
		got, err := joinURL("https://app.example.com/base", path)
		if err != nil {
			return
		}
		u, err := url.Parse(got)
		if err != nil || u.Scheme != "https" || u.Host != "app.example.com" || u.User != nil || !strings.HasPrefix(u.Path, "/base") {
			t.Fatalf("joinURL(%q) = %q (%v)", path, got, err)
		}
		if again, err := joinURL("https://app.example.com/base", strings.TrimPrefix(got, "https://app.example.com/base")); err != nil || again != got {
			t.Fatalf("joinURL(%q) = %q, then %q, %v", path, got, again, err)
		}
	})
}

func TestURLOfContext(t *testing.T) {
	var app AppConfig
	var links [2]string
	var cmd *core.Command[core.NoInput, core.NoOutput]
	_, err := New(Options[core.App]{
		Env: NewEnv(map[string]string{"APP_URL": "https://api.example.com", "APP_FRONTEND_URL": "https://app.example.com/"}),
		Register: func(a *core.App) {
			cmd = a.Command(func(ctx context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
				var errs [3]error
				app, errs[0] = AppOf(ctx)
				links[0], errs[1] = URL(ctx, "/verify?token=a")
				links[1], errs[2] = FrontendURL(ctx, "/invoices/42")
				return core.NoOutput{}, errors.Join(errs[:]...)
			})
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cmd.Call(t.Context(), core.NoInput{}); err != nil {
		t.Fatal(err)
	}
	if app.URL != "https://api.example.com" || app.FrontendURL != "https://app.example.com" {
		t.Errorf("AppOf = %+v", app)
	}
	if links != [2]string{"https://api.example.com/verify?token=a", "https://app.example.com/invoices/42"} {
		t.Errorf("links = %q", links)
	}
	for name, f := range map[string]func(context.Context, string) (string, error){"URL": URL, "FrontendURL": FrontendURL} {
		if got, err := f(context.Background(), "/a"); err == nil || got != "" || !strings.Contains(err.Error(), "origo: "+name+": ") {
			t.Errorf("%s(Background) = %q, %v", name, got, err)
		}
	}
}

func TestDeployCheckURLs(t *testing.T) {
	const notSet, notHTTPS = "is not set, or is localhost", "is not https"
	for _, tc := range []struct{ url, frontend, wantURL, wantFrontend string }{
		{"", "", notSet, ""},
		{"https://api.example.com", "", "", ""},
		{"https://api.example.com", "https://app.example.com", "", ""},
		{"https://localhost:8080", "https://app.example.com", notSet, ""},
		{"http://127.0.0.1", "", notSet, ""},
		{"http://api.example.com", "", notHTTPS, ""},
		{"https://api.example.com", "http://localhost:5173", "", notSet},
		{"https://api.example.com", "http://app.example.com", "", notHTTPS},
	} {
		o := Options[core.App]{Env: NewEnv(map[string]string{"APP_ENV": "production", "APP_URL": tc.url, "APP_FRONTEND_URL": tc.frontend})}
		_, code, out, _ := runBuiltin(t, o, "deploy:check")
		for name, want := range map[string]string{"APP_URL": tc.wantURL, "APP_FRONTEND_URL": tc.wantFrontend} {
			line := "warning deploy-url: " + name + " " + want
			if code != 0 || strings.Contains(out, line) != (want != "") {
				t.Errorf("%+v: exit %d, want %q:\n%s", tc, code, line, out)
			}
		}
	}
}
