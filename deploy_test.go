package origo

import (
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/go-origo/origo/cli"
	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/mcp"
	"github.com/go-origo/origo/web"
	"github.com/go-origo/origo/ws"
)

func deployOptions(vars map[string]string, cfg Config) Options[core.App] {
	return Options[core.App]{
		Config: cfg,
		Env:    NewEnv(vars),
		Configure: func(_ *Config, env *Env) {
			_ = env.Require("API_SECRET")
		},
		Register: func(a *core.App) { a.HTTP("POST /greet").Command(greet) },
	}
}

func TestBuiltinDeployCheck(t *testing.T) {
	const secret = "s3cr3t-deploy-value"
	open := Config{
		Channels: []core.Channel{
			web.New(web.Config{Docs: &web.DocsConfig{}, ReadTimeout: web.NoTimeout}),
			cli.New(cli.Config{Yes: true}),
			mcp.New(mcp.Config{Path: "/mcp"}),
			ws.New(ws.Config{IdleTimeout: ws.NoTimeout}),
		},
	}
	_, code, out, _ := runBuiltin(t, deployOptions(map[string]string{"APP_ENV": "staging", "HTTP_ADDR": "localhost:9000", "MCP_ALLOWED_ORIGINS": secret}, open), "deploy:check")
	if code != 1 {
		t.Fatalf("exit %d, want 1 for the missing API_SECRET:\n%s", code, out)
	}
	for _, want := range []string{
		"error deploy-config: API_SECRET is missing",
		`warning deploy-env: APP_ENV is "staging"`,
		"warning deploy-version",
		"warning deploy-url: APP_URL is not set",
		"warning deploy-cli-yes",
		"warning deploy-addr",
		"warning deploy-health",
		"warning deploy-docs",
		"warning deploy-csrf",
		"warning deploy-timeouts: HTTP_READ_TIMEOUT",
		"warning deploy-hosts: MCP",
		"warning deploy-mcp-init",
		"warning deploy-hosts: WebSocket",
		"warning deploy-timeouts: the WebSocket IdleTimeout",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in\n%s", want, out)
		}
	}
	if strings.Contains(out, secret) || !strings.HasPrefix(out, "error ") {
		t.Errorf("a value leaked, or errors are not first:\n%s", out)
	}

	ready := Config{
		Channels: []core.Channel{
			web.New(web.Config{Addr: ":8080", Health: "/up", CrossOrigin: http.NewCrossOriginProtection()}),
			mcp.New(mcp.Config{Path: "/mcp", AllowedHosts: []string{"api.example.com"}, RequireInitialize: true}),
			ws.New(ws.Config{AllowedHosts: []string{"api.example.com"}}),
		},
	}
	vars := map[string]string{"APP_ENV": "production", "APP_VERSION": "1.2.3", "APP_URL": "https://api.example.com", "API_SECRET": secret}
	if _, code, out, errOut := runBuiltin(t, deployOptions(vars, ready), "deploy:check"); code != 0 || out != "ready for production\n" {
		t.Fatalf("ready config = %d %q %s", code, out, errOut)
	}

	// Warnings fail only with --strict.
	delete(vars, "APP_VERSION")
	if _, code, _, _ := runBuiltin(t, deployOptions(vars, ready), "deploy:check"); code != 0 {
		t.Fatalf("a warning failed without --strict: %d", code)
	}
	if _, code, out, _ := runBuiltin(t, deployOptions(vars, ready), "deploy:check", "--strict", "--json"); code != 1 || !strings.Contains(out, `"ok":false`) || !strings.Contains(out, `"code":"deploy-version"`) {
		t.Fatalf("--strict --json = %d %s", code, out)
	}
}

func TestBuiltinDeployCheckEnvFile(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "production.env")
	if err := os.WriteFile(file, []byte("APP_ENV=production\nAPP_VERSION=1\nAPP_URL=https://api.example.com\nAPI_SECRET=x\nHTTP_ADDR=:80\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	o := deployOptions(nil, Config{Channels: []core.Channel{web.New(web.Config{Health: "-", CrossOrigin: http.NewCrossOriginProtection()})}})
	if _, code, out, errOut := runBuiltin(t, o, "deploy:check", "--env-file", file); code != 0 || out != "ready for production\n" {
		t.Fatalf("--env-file = %d %q %s", code, out, errOut)
	}

	// The same file read as .env is reported as such.
	t.Chdir(dir)
	if err := os.Rename(file, ".env"); err != nil {
		t.Fatal(err)
	}
	o.Env = nil
	if _, _, out, _ := runBuiltin(t, o, "deploy:check"); !strings.Contains(out, "deploy-dotenv: API_SECRET, APP_ENV") {
		t.Fatalf(".env not reported:\n%s", out)
	}
}

func TestModuleDeploy(t *testing.T) {
	log := &lifeLog{}
	o := lifeOptions(log, func(a, _ *lifeConfig) { a.DeployMessage = "pool without TLS" })
	o.Channels = append(o.Channels, web.New(web.Config{}))
	o.Register = func(a *core.App) { a.HTTP("GET /x").Command(greet) }
	_, _, out, _ := runBuiltin(t, o, "deploy:check")
	if !strings.Contains(out, "warning deploy-module: lifea: pool without TLS") || len(log.get()) != 0 {
		t.Fatalf("module deploy (calls %v):\n%s", log.get(), out)
	}
}

// What a module uses is information: it comes last and never fails, even with --strict.
func TestModuleUses(t *testing.T) {
	vars := map[string]string{"APP_ENV": "production", "APP_VERSION": "1", "APP_URL": "https://api.example.com", "API_SECRET": "x"}
	o := deployOptions(vars, Config{Channels: []core.Channel{web.New(web.Config{Addr: ":80", Health: "/up", CrossOrigin: http.NewCrossOriginProtection()})}})
	message := ""
	o.Configure = func(cfg *Config, _ *Env) {
		c := Section[lifeAConfig](cfg)
		c.UsesMessage, c.DeployMessage = "postmark", message
	}
	if _, code, out, _ := runBuiltin(t, o, "deploy:check", "--strict"); code != 0 || out != "ready for production\ninfo deploy-uses: lifea: postmark\n" {
		t.Fatalf("exit %d:\n%s", code, out)
	}
	message = "clear text"
	if _, code, out, _ := runBuiltin(t, o, "deploy:check", "--strict"); code != 1 || out != "warning deploy-module: lifea: clear text\ninfo deploy-uses: lifea: postmark\n" {
		t.Fatalf("exit %d:\n%s", code, out)
	}
}

// Every origin is the default of CORS, and only a risk once requests carry cookies.
func TestDeployCheckCORS(t *testing.T) {
	trusted := []string{"https://app.example.com"}
	for name, tc := range map[string]struct {
		cors    web.CORSConfig
		disable bool
		warns   bool
	}{
		"default":                      {},
		"every origin":                 {cors: web.CORSConfig{AllowedOrigins: []string{"*"}}},
		"credentials, no origins":      {cors: web.CORSConfig{AllowCredentials: true}, warns: true},
		"credentials, every origin":    {cors: web.CORSConfig{AllowCredentials: true, AllowedOrigins: []string{"https://app.example.com", "*"}}, warns: true},
		"credentials, trusted origins": {cors: web.CORSConfig{AllowCredentials: true, AllowedOrigins: trusted}},
		"credentials, a pattern": {cors: web.CORSConfig{AllowCredentials: true, AllowedOriginPatterns: []*regexp.Regexp{
			regexp.MustCompile(`^https://pr-\d+\.example\.com$`),
		}}},
		"disabled": {cors: web.CORSConfig{AllowCredentials: true}, disable: true},
	} {
		t.Run(name, func(t *testing.T) {
			cfg := Config{Channels: []core.Channel{web.New(web.Config{
				Addr: ":8080", CrossOrigin: http.NewCrossOriginProtection(), CORS: tc.cors, DisableCORS: tc.disable,
			})}}
			vars := map[string]string{"APP_ENV": "production", "APP_VERSION": "1.2.3", "API_SECRET": "x"}
			_, code, out, errOut := runBuiltin(t, deployOptions(vars, cfg), "deploy:check")
			if code != 0 || strings.Contains(out, "warning deploy-cors") != tc.warns {
				t.Errorf("deploy:check = %d %q %s", code, out, errOut)
			}
		})
	}
}
