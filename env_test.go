package origo

import (
	"bytes"
	"encoding/json/v2"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-origo/origo/cli"
	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/cron"
	"github.com/go-origo/origo/mcp"
	"github.com/go-origo/origo/web"
	"github.com/go-origo/origo/ws"
)

func TestReadEnvAndPrecedence(t *testing.T) {
	dir := t.TempDir()
	content := "APP_NAME=from-dotenv\nHTTP_ADDR=127.0.0.1:7000\nONLY_DOT=yes\n"
	if err := os.WriteFile(filepath.Join(dir, ".env"), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("APP_NAME", "from-process")

	e := ReadEnv(dir)
	if err := e.Err(); err != nil {
		t.Fatalf("ReadEnv err = %v", err)
	}
	if got := e.String("APP_NAME", ""); got != "from-process" {
		t.Errorf("APP_NAME = %q, want process env to win over .env", got)
	}
	if got := e.String("HTTP_ADDR", ""); got != "127.0.0.1:7000" {
		t.Errorf("HTTP_ADDR = %q, want 127.0.0.1:7000", got)
	}
	if !e.Bool("ONLY_DOT", false) {
		t.Error("ONLY_DOT = false, want true")
	}
}

func TestReadEnvMissingVsReadEnvFileMissing(t *testing.T) {
	dir := t.TempDir()
	if err := ReadEnv(dir).Err(); err != nil {
		t.Fatalf("ReadEnv on missing .env = %v, want nil", err)
	}
	missing := filepath.Join(dir, "nope.env")
	if err := ReadEnvFile(missing).Err(); err == nil || !strings.Contains(err.Error(), "nope.env") {
		t.Fatalf("ReadEnvFile on missing file = %v, want error naming file", err)
	}
}

func TestReadEnvOversizedFailsClosed(t *testing.T) {
	dir := t.TempDir()
	big := append([]byte("A="), bytes.Repeat([]byte("x"), maxDotEnvBytes+10)...)
	if err := os.WriteFile(filepath.Join(dir, ".env"), big, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := ReadEnv(dir).Err(); err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("ReadEnv oversized = %v, want size error", err)
	}
}

func TestEnvMethods(t *testing.T) {
	e := NewEnv(map[string]string{
		"STR":     "hello",
		"EMPTY":   "",
		"INT":     " 42 ",
		"INT64":   "1048576",
		"BOOL_T":  "yes",
		"BOOL_F":  "off",
		"DUR":     "45s",
		"LIST":    " a.example.com , , b.example.com ",
		"P_TOKEN": "secret",
	})

	if v, ok := e.Lookup("EMPTY"); !ok || v != "" {
		t.Errorf("Lookup(EMPTY) = (%q, %v)", v, ok)
	}
	if got := e.String("EMPTY", "fallback"); got != "fallback" {
		t.Errorf("String(EMPTY) = %q, want fallback", got)
	}
	if got := e.String("STR", "fallback"); got != "hello" {
		t.Errorf("String(STR) = %q", got)
	}
	if got := e.Int("INT", 0); got != 42 {
		t.Errorf("Int = %d", got)
	}
	if got := e.Int64("INT64", 0); got != 1048576 {
		t.Errorf("Int64 = %d", got)
	}
	if !e.Bool("BOOL_T", false) || e.Bool("BOOL_F", true) {
		t.Errorf("Bool parsing failed")
	}
	if got := e.Duration("DUR", 0); got != 45*time.Second {
		t.Errorf("Duration = %v", got)
	}
	if got := e.List("LIST"); !slices.Equal(got, []string{"a.example.com", "b.example.com"}) {
		t.Errorf("List = %v", got)
	}
	if got := e.WithPrefix("P_").Require("TOKEN"); got != "secret" {
		t.Errorf("WithPrefix Require = %q", got)
	}
	if err := e.Err(); err != nil {
		t.Fatalf("unexpected Err = %v", err)
	}

	// Verify With returns an isolated copy.
	e2 := e.With(map[string]string{"STR": "override"})
	if e.String("STR", "") != "hello" || e2.String("STR", "") != "override" {
		t.Errorf("With mutated original: e=%q e2=%q", e.String("STR", ""), e2.String("STR", ""))
	}

	// Verify errors accumulate on shared prefix views.
	bad := NewEnv(map[string]string{
		"BAD_INT":  "nope",
		"BAD_I64":  "nope",
		"BAD_BOOL": "maybe",
		"BAD_DUR":  "tomorrow",
	})
	_ = bad.Int("BAD_INT", 1)
	_ = bad.Int64("BAD_I64", 1)
	_ = bad.Bool("BAD_BOOL", false)
	_ = bad.Duration("BAD_DUR", time.Second)
	_ = bad.WithPrefix("APP_").Require("SECRET")
	err := bad.Err()
	if err == nil {
		t.Fatal("expected errors")
	}
	for _, want := range []string{"BAD_INT", "BAD_I64", "BAD_BOOL", "BAD_DUR", "APP_SECRET"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("Err() = %v, missing %q", err, want)
		}
	}

	// Nil receiver safety.
	var nilEnv *Env
	if _, ok := nilEnv.Lookup("X"); ok || nilEnv.String("X", "d") != "d" || nilEnv.Err() != nil {
		t.Error("nil *Env behaved unexpectedly")
	}
}

// A client that Configure can't open fails the app and env:check, which name the variable.
func TestEnvInvalid(t *testing.T) {
	o := Options[core.App]{
		Config: Config{Channels: []core.Channel{cli.New(cli.Config{})}},
		Env:    NewEnv(map[string]string{"BROKER_URL": "redis:"}),
		Configure: func(_ *Config, env *Env) {
			if url := env.String("BROKER_URL", ""); url != "" {
				env.Invalid("BROKER_URL", errors.New("no host"))
			}
			env.Invalid("OTHER", nil)
		},
	}
	if _, err := New(o); err == nil || err.Error() != "origo: env BROKER_URL: no host" {
		t.Errorf("New = %v", err)
	}
	r, code, _ := envCheckJSON(t, o, "--example=")
	if code == 0 || !slices.Equal(r.Problems, []string{"BROKER_URL is invalid"}) || varOf(r, "BROKER_URL").Status != "invalid" {
		t.Errorf("env:check: exit %d, %+v", code, r)
	}
}

func TestEnvGlobal(t *testing.T) {
	e := NewEnv(map[string]string{"AWS_REGION": "eu-west-1", "EMPTY": "", "APP_AWS_REGION": "no"})
	view := e.WithPrefix("APP_").WithPrefix("DRIVE_")
	if v, ok := view.Global("AWS_REGION"); !ok || v != "eu-west-1" {
		t.Errorf("Global(AWS_REGION) = (%q, %v)", v, ok)
	}
	if v, ok := view.Global("EMPTY"); !ok || v != "" {
		t.Errorf("Global(EMPTY) = (%q, %v)", v, ok)
	}
	if v, ok := view.Global("MISSING"); ok || v != "" {
		t.Errorf("Global(MISSING) = (%q, %v)", v, ok)
	}
	if v, ok := (*Env)(nil).Global("AWS_REGION"); ok || v != "" {
		t.Errorf("nil Global = (%q, %v)", v, ok)
	}
	if !e.seen.has("AWS_REGION") || e.seen.has("APP_DRIVE_AWS_REGION") {
		t.Error("Global did not record the plain name")
	}
}

func TestEnvExportDoesNotOverwriteProcessEnv(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, ".env"), []byte("ORIGO_EXPORT_NEW=fromdot\nORIGO_EXPORT_KEEP=fromdot\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ORIGO_EXPORT_KEEP", "fromproc")
	t.Cleanup(func() { _ = os.Unsetenv("ORIGO_EXPORT_NEW") })

	if err := ReadEnv(dir).Export(); err != nil {
		t.Fatalf("Export = %v", err)
	}
	if got := os.Getenv("ORIGO_EXPORT_NEW"); got != "fromdot" {
		t.Errorf("ORIGO_EXPORT_NEW = %q, want fromdot", got)
	}
	if got := os.Getenv("ORIGO_EXPORT_KEEP"); got != "fromproc" {
		t.Errorf("ORIGO_EXPORT_KEEP = %q, want fromproc", got)
	}
}

func TestApplyEnvOverridesAllChannels(t *testing.T) {
	baseHTTP := &web.Config{Addr: "127.0.0.1:8080", ShutdownTimeout: 5 * time.Second}
	baseCLI := &cli.Config{}
	baseMCP := &mcp.Config{Path: "/old-mcp"}
	baseWS := &ws.Config{Path: "/old-ws"}
	baseCron := &cron.Config{}
	origCfg := Config{
		Name: "Old", Version: "0.1.0", Description: "Old desc",
		Channels: []core.Channel{
			web.New(*baseHTTP),
			cli.New(*baseCLI),
			mcp.New(*baseMCP),
			ws.New(*baseWS),
			cron.New(*baseCron),
		},
	}

	env := NewEnv(map[string]string{
		"APP_NAME":                     "Todos",
		"APP_VERSION":                  "2.0.0",
		"APP_DESCRIPTION":              "Task service",
		"HTTP_ADDR":                    "0.0.0.0:9090",
		"HTTP_MAX_BODY_BYTES":          "64",
		"HTTP_READ_HEADER_TIMEOUT":     "3s",
		"HTTP_READ_TIMEOUT":            "none",
		"HTTP_WRITE_TIMEOUT":           "12s",
		"HTTP_IDLE_TIMEOUT":            "off",
		"HTTP_SHUTDOWN_TIMEOUT":        "30s",
		"HTTP_OPENAPI_PATH":            "-",
		"HTTP_HEALTH":                  "/up",
		"HTTP_DISABLE_STARTUP_MESSAGE": "true",
		"CLI_YES":                      "true",
		"CLI_NO_COLOR":                 "1",
		"MCP_PATH":                     "/ai",
		"MCP_ALLOWED_HOSTS":            "api.example.com, internal.local:8080",
		"MCP_ALLOWED_ORIGINS":          "https://app.example.com",
		"MCP_SESSION_TTL":              "15m",
		"MCP_REQUIRE_INITIALIZE":       "true",
		"MCP_MAX_SESSIONS":             "100",
		"MCP_MAX_SESSIONS_PER_CLIENT":  "10",
		"WS_PATH":                      "/live",
		"WS_ALLOWED_HOSTS":             "ws.example.com",
		"WS_ALLOWED_ORIGINS":           "https://ws.example.com",
		"WS_MAX_MESSAGE_BYTES":         "2048",
		"WS_MAX_IN_FLIGHT":             "8",
		"WS_IDLE_TIMEOUT":              "none",
		"WS_WRITE_TIMEOUT":             "none",
		"CRON_LOCATION":                "Europe/Rome",
		"CRON_OVERLAP":                 "true",
	})

	cfg := origCfg.clone()
	applyEnv(&cfg, env)
	if err := env.Err(); err != nil {
		t.Fatalf("applyEnv err = %v", err)
	}

	if cfg.Name != "Todos" || cfg.Version != "2.0.0" || cfg.Description != "Task service" {
		t.Errorf("App = %+v", cfg.AppConfig)
	}
	if cfg.http.Addr != "0.0.0.0:9090" || cfg.http.MaxBodyBytes != 64 ||
		cfg.http.ReadHeaderTimeout != 3*time.Second || cfg.http.ReadTimeout != web.NoTimeout ||
		cfg.http.WriteTimeout != 12*time.Second || cfg.http.IdleTimeout != web.NoTimeout ||
		cfg.http.ShutdownTimeout != 30*time.Second || cfg.http.OpenAPIPath != "-" || cfg.http.Health != "/up" ||
		!cfg.http.DisableStartupMessage {
		t.Errorf("HTTP = %+v", cfg.http)
	}
	if !cfg.cli.Yes || !cfg.cli.NoColor {
		t.Errorf("CLI = %+v", cfg.cli)
	}
	if cfg.mcp.Path != "/ai" || !slices.Equal(cfg.mcp.AllowedHosts, []string{"api.example.com", "internal.local:8080"}) ||
		!slices.Equal(cfg.mcp.AllowedOrigins, []string{"https://app.example.com"}) ||
		cfg.mcp.SessionTTL != 15*time.Minute || !cfg.mcp.RequireInitialize ||
		cfg.mcp.MaxSessions != 100 || cfg.mcp.MaxSessionsPerClient != 10 {
		t.Errorf("MCP = %+v", cfg.mcp)
	}
	if cfg.ws.Path != "/live" || !slices.Equal(cfg.ws.AllowedHosts, []string{"ws.example.com"}) ||
		!slices.Equal(cfg.ws.AllowedOrigins, []string{"https://ws.example.com"}) ||
		cfg.ws.MaxMessageBytes != 2048 || cfg.ws.MaxInFlight != 8 ||
		cfg.ws.IdleTimeout != ws.NoTimeout || cfg.ws.WriteTimeout != ws.NoTimeout {
		t.Errorf("WS = %+v", cfg.ws)
	}
	if cfg.cron.Location == nil || cfg.cron.Location.String() != "Europe/Rome" || !cfg.cron.Overlap {
		t.Errorf("Cron = %+v", cfg.cron)
	}

	// Verify caller structs were never mutated.
	if baseHTTP.Addr != "127.0.0.1:8080" || baseHTTP.ShutdownTimeout != 5*time.Second ||
		baseMCP.Path != "/old-mcp" || baseWS.Path != "/old-ws" || baseCron.Overlap {
		t.Error("applyEnv mutated caller config structs")
	}
}

func TestHTTPDocsOff(t *testing.T) {
	for v, on := range map[string]bool{"": true, "true": true, "false": false} {
		docs := &web.DocsConfig{}
		base := &web.Config{Docs: docs}
		cfg, _, err := configure(Options[core.App]{Config: Config{Channels: []core.Channel{web.New(*base)}}, Env: NewEnv(map[string]string{"HTTP_DOCS": v})})
		if err != nil {
			t.Fatal(err)
		}
		if (cfg.http.Docs != nil) != on || base.Docs != docs {
			t.Errorf("HTTP_DOCS=%q: docs on = %v, want %v, with the app's own config unchanged", v, cfg.http.Docs != nil, on)
		}
	}
	cfg, _, err := configure(Options[core.App]{Config: Config{Channels: []core.Channel{web.New(web.Config{})}}, Env: NewEnv(map[string]string{"HTTP_DOCS": "true"})})
	if err != nil || cfg.http.Docs != nil {
		t.Errorf("HTTP_DOCS=true gave docs to an app without them: %v, %v", cfg.http.Docs, err)
	}
}

func TestHTTPAddrAndPORT(t *testing.T) {
	type vars = map[string]string
	const configured = "127.0.0.1:8080"
	for name, tc := range map[string]struct {
		process, dotEnv, options vars
		prefix                   string
		want                     string // the address, or the error when it starts with !
	}{
		"neither":                  {want: configured},
		"PORT":                     {process: vars{"PORT": "10000"}, want: "127.0.0.1:10000"},
		"PORT has no prefix":       {process: vars{"PORT": "10000"}, prefix: "SHOP_", want: "127.0.0.1:10000"},
		"HTTP_ADDR in the process": {process: vars{"PORT": "10000", "HTTP_ADDR": ":9000"}, want: ":9000"},
		"HTTP_ADDR with a prefix":  {process: vars{"PORT": "10000", "SHOP_HTTP_ADDR": ":9000"}, prefix: "SHOP_", want: ":9000"},
		"HTTP_ADDR in .env":        {process: vars{"PORT": "10000"}, dotEnv: vars{"HTTP_ADDR": ":9000"}, want: ":9000"},
		"HTTP_ADDR in options":     {process: vars{"PORT": "10000"}, options: vars{"HTTP_ADDR": ":9000"}, want: ":9000"},
		"HTTP_ADDR empty":          {process: vars{"PORT": "10000", "HTTP_ADDR": ""}, want: "127.0.0.1:10000"},
		"HTTP_HOST":                {process: vars{"HTTP_HOST": "0.0.0.0"}, want: "0.0.0.0:8080"},
		"HTTP_HOST and PORT":       {process: vars{"HTTP_HOST": "0.0.0.0", "PORT": "10000"}, want: "0.0.0.0:10000"},
		"HTTP_HOST in .env, IPv6":  {process: vars{"PORT": "10000"}, dotEnv: vars{"HTTP_HOST": "[::]"}, want: "[::]:10000"},
		"HTTP_HOST and HTTP_ADDR":  {process: vars{"HTTP_HOST": "0.0.0.0", "HTTP_ADDR": ":9000"}, want: ":9000"},
		"PORT in .env":             {dotEnv: vars{"PORT": "10000"}, want: configured},
		"PORT in options":          {options: vars{"PORT": "10000"}, want: configured},
		"PORT empty":               {process: vars{"PORT": ""}, want: configured},
		"PORT not a number":        {process: vars{"PORT": "tcp://10.0.0.1:80"}, want: `!origo: env PORT="tcp://10.0.0.1:80": must be a port`},
		"PORT zero":                {process: vars{"PORT": "0"}, want: `!origo: env PORT="0": must be a port`},
		"PORT too large":           {process: vars{"PORT": "65536"}, want: `!origo: env PORT="65536": must be a port`},
		"invalid but not used":     {process: vars{"PORT": "x", "HTTP_ADDR": ":9000"}, want: ":9000"},
	} {
		t.Run(name, func(t *testing.T) {
			for _, k := range []string{"PORT", "HTTP_HOST", "HTTP_ADDR", "SHOP_HTTP_ADDR"} {
				t.Setenv(k, "") // restores it
				if v, ok := tc.process[k]; ok {
					t.Setenv(k, v)
				} else if err := os.Unsetenv(k); err != nil {
					t.Fatal(err)
				}
			}
			dir := t.TempDir()
			var file strings.Builder
			for k, v := range tc.dotEnv {
				file.WriteString(k + "=" + v + "\n")
			}
			if err := os.WriteFile(filepath.Join(dir, ".env"), []byte(file.String()), 0o600); err != nil {
				t.Fatal(err)
			}
			cfg, _, err := configure(Options[core.App]{
				Config: Config{Channels: []core.Channel{web.New(web.Config{Addr: configured})}}, Env: ReadEnv(dir).With(tc.options), EnvPrefix: tc.prefix,
			})
			if want, ok := strings.CutPrefix(tc.want, "!"); ok {
				if err == nil || !strings.Contains(err.Error(), want) {
					t.Fatalf("err = %v, want %q", err, want)
				}
			} else if err != nil || cfg.http.Addr != tc.want {
				t.Fatalf("Addr = %q, %v, want %q", cfg.http.Addr, err, tc.want)
			}
		})
	}

	// An app whose Env is not the process's does not see its PORT.
	t.Setenv("PORT", "10000")
	if cfg, _, err := configure(Options[core.App]{Config: Config{Channels: []core.Channel{web.New(web.Config{Addr: configured})}}, Env: NewEnv(nil)}); err != nil || cfg.http.Addr != configured {
		t.Errorf("NewEnv(nil): Addr = %q, %v", cfg.http.Addr, err)
	}
}

func TestEnvOverridesDisabledChannelsIgnored(t *testing.T) {
	// Even invalid HTTP/WS/MCP/Cron env values are ignored when those channels are nil.
	app, err := New(Options[core.App]{
		Config: Config{Channels: []core.Channel{cli.New(cli.Config{})}},
		Env: NewEnv(map[string]string{
			"HTTP_ADDR":             "0.0.0.0:9999",
			"HTTP_SHUTDOWN_TIMEOUT": "not-a-duration",
			"WS_MAX_IN_FLIGHT":      "bad",
			"MCP_SESSION_TTL":       "bad",
			"CRON_LOCATION":         "Mars/Olympus",
		}),
		Register: func(a *core.App) {
			a.CLI("greet").Command(greet)
		},
	})
	if err != nil {
		t.Fatalf("New = %v, want nil (disabled channels should be ignored)", err)
	}
	if _, err := web.Handler(app); err == nil {
		t.Fatal("HTTP channel was unexpectedly enabled by HTTP_ADDR")
	}
}

func TestNewAppliesEnvOverridesEndToEnd(t *testing.T) {
	app, err := New(Options[core.App]{
		Config: Config{
			Name: "CodeName", Version: "1.0.0",
			Channels: []core.Channel{web.New(web.Config{MaxBodyBytes: 1 << 20})},
		},
		Env: NewEnv(map[string]string{
			"APP_NAME":            "EnvName",
			"APP_VERSION":         "3.2.1",
			"HTTP_MAX_BODY_BYTES": "16",
			"HTTP_OPENAPI_PATH":   "-",
		}),
		Register: func(a *core.App) {
			a.HTTP("POST /greet").Command(greet)
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	// OpenAPI spec still reflects env-overridden AppConfig.
	spec, err := web.Spec(app)
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Info struct {
			Title   string `json:"title"`
			Version string `json:"version"`
		} `json:"info"`
	}
	if err := json.Unmarshal(spec, &doc); err != nil {
		t.Fatal(err)
	}
	if doc.Info.Title != "EnvName" || doc.Info.Version != "3.2.1" {
		t.Errorf("OpenAPI info = %+v, want EnvName 3.2.1", doc.Info)
	}

	// OpenAPI route disabled via HTTP_OPENAPI_PATH=- and body limit enforced at 16 bytes.
	h, err := web.Handler(app)
	if err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "http://localhost/openapi.json", nil))
	if w.Code != http.StatusNotFound {
		t.Errorf("GET /openapi.json = %d, want 404 when HTTP_OPENAPI_PATH=-", w.Code)
	}

	r := httptest.NewRequest(http.MethodPost, "http://localhost/greet", strings.NewReader(`{"name":"0123456789abcdef"}`))
	r.Header.Set("Content-Type", "application/json")
	w = httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("POST /greet with >16B body = %d, want 413", w.Code)
	}
}

func TestNewEnvPrefixAndFailClosed(t *testing.T) {
	tests := []struct {
		name   string
		prefix string
		vars   map[string]string
		want   string
	}{
		{
			name: "invalid shutdown timeout",
			vars: map[string]string{"HTTP_SHUTDOWN_TIMEOUT": "abc"},
			want: "HTTP_SHUTDOWN_TIMEOUT",
		},
		{
			name: "zero shutdown timeout",
			vars: map[string]string{"HTTP_SHUTDOWN_TIMEOUT": "0s"},
			want: "HTTP_SHUTDOWN_TIMEOUT",
		},
		{
			name: "negative body limit",
			vars: map[string]string{"HTTP_MAX_BODY_BYTES": "-10"},
			want: "HTTP_MAX_BODY_BYTES",
		},
		{
			name: "invalid read timeout",
			vars: map[string]string{"HTTP_READ_TIMEOUT": "forever"},
			want: "HTTP_READ_TIMEOUT",
		},
		{
			name: "invalid cron timezone",
			vars: map[string]string{"CRON_LOCATION": "Mars/Phobos"},
			want: "CRON_LOCATION",
		},
		{
			name:   "prefixed invalid duration reports full name",
			prefix: "TODOAPP_",
			vars:   map[string]string{"TODOAPP_HTTP_SHUTDOWN_TIMEOUT": "nope"},
			want:   "TODOAPP_HTTP_SHUTDOWN_TIMEOUT",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := New(Options[core.App]{
				Config:    Config{Channels: []core.Channel{web.New(web.Config{}), cron.New(cron.Config{})}},
				Env:       NewEnv(tc.vars),
				EnvPrefix: tc.prefix,
			})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("New = %v, want error containing %q", err, tc.want)
			}
		})
	}
}

func TestNewConfigureCallbackAndRepeatability(t *testing.T) {
	opts := Options[core.App]{
		Config: Config{Channels: []core.Channel{web.New(web.Config{Addr: "127.0.0.1:8080"})}},
		Env: NewEnv(map[string]string{
			"HTTP_ADDR":   "0.0.0.0:8080",
			"CUSTOM_NAME": "Configured",
		}),
		Configure: func(cfg *Config, env *Env) {
			if cfg.http.Addr != "0.0.0.0:8080" {
				t.Errorf("Configure saw Addr = %q, want env-overridden 0.0.0.0:8080", cfg.http.Addr)
			}
			cfg.Name = env.Require("CUSTOM_NAME")
		},
		Register: func(a *core.App) {
			a.HTTP("POST /greet").Command(greet)
		},
	}

	for range 2 {
		app, err := New(opts)
		if err != nil {
			t.Fatal(err)
		}
		spec, err := web.Spec(app)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Contains(spec, []byte(`"title":"Configured"`)) {
			t.Fatalf("spec missing Configure title: %s", spec)
		}
	}

	// Missing required variable in Configure fails New.
	if _, err := New(Options[core.App]{
		Config: Config{Channels: []core.Channel{web.New(web.Config{})}},
		Env:    NewEnv(nil),
		Configure: func(cfg *Config, env *Env) {
			cfg.Name = env.Require("CUSTOM_NAME")
		},
	}); err == nil || !strings.Contains(err.Error(), "CUSTOM_NAME") {
		t.Fatalf("New with missing required var = %v", err)
	}
}

func TestNewDefaultReadsProcessEnv(t *testing.T) {
	t.Setenv("APP_NAME", "FromProcessEnv")
	app, err := New(Options[core.App]{
		Config: Config{Channels: []core.Channel{web.New(web.Config{})}},
		Register: func(a *core.App) {
			a.HTTP("POST /greet").Command(greet)
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	spec, err := web.Spec(app)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(spec, []byte(`"title":"FromProcessEnv"`)) {
		t.Fatalf("spec = %s, want FromProcessEnv", spec)
	}
}

func TestNewReadsDotEnvFromWorkingDir(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, ".env"), []byte("APP_NAME=FromDotEnvFile\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)

	app, err := New(Options[core.App]{
		Config: Config{Channels: []core.Channel{web.New(web.Config{})}},
		Register: func(a *core.App) {
			a.HTTP("POST /greet").Command(greet)
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	spec, err := web.Spec(app)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(spec, []byte(`"title":"FromDotEnvFile"`)) {
		t.Fatalf("spec = %s, want FromDotEnvFile", spec)
	}
}
