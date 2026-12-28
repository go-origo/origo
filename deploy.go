package origo

import (
	"cmp"
	"errors"
	"fmt"
	"io"
	"net"
	"slices"
	"strings"

	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/cron"
	"github.com/go-origo/origo/internal/channel"
	"github.com/go-origo/origo/internal/manifest"
	"github.com/go-origo/origo/internal/runlock"
	"github.com/go-origo/origo/internal/term"
	"github.com/go-origo/origo/web"
	"github.com/go-origo/origo/ws"
)

// deployFinding is one problem deploy:check reports. Its code never changes
// meaning once released, and its message never quotes a value.
type deployFinding struct {
	Code     string `json:"code"`
	Severity string `json:"severity"` // error or warning
	Message  string `json:"message"`
}

type deployReport struct {
	OK       bool            `json:"ok"`
	Env      string          `json:"env"`
	Findings []deployFinding `json:"findings"`
}

// errDeployCheck makes deploy:check exit with status 1 once it printed its report.
var errDeployCheck = errors.New("deploy:check found problems")

// deployCheck runs the configuration stage of o, as env:check does, and reports
// what the configuration lacks for production. It starts the modules only for
// oneRunnerFinding, once the configuration is valid.
func deployCheck[S any, P interface {
	*S
	Build() error
}](o Options[S], args []string, w io.Writer) error {
	fs := flags("deploy:check")
	envFile := fs.String("env-file", "", "read the environment from this file and the process instead of .env")
	strict := fs.Bool("strict", false, "fail on warnings too")
	asJSON := fs.Bool("json", false, "print JSON")
	pos, err := parse(fs, args, w)
	if err != nil {
		return err
	}
	if len(pos) > 0 {
		return usage("takes no arguments, got %q", pos[0])
	}
	if *envFile != "" {
		o.Env = ReadEnvFile(*envFile)
	}
	cfg, env, cfgErr := configure(o)
	r := deployReport{Env: cfg.App.Env, Findings: deployFindings(cfg, env, cfgErr, *envFile == "")}
	if cfgErr == nil && cfg.Cron != nil && runlock.Lock != nil {
		r.Findings = append(r.Findings, oneRunnerFinding[S, P](o)...)
	}
	r.OK = !slices.ContainsFunc(r.Findings, func(f deployFinding) bool { return f.Severity == "error" || *strict })
	if *asJSON {
		b, err := channel.MarshalJSON(r)
		if err != nil {
			return err
		}
		if _, err := fmt.Fprintf(w, "%s\n", b); err != nil {
			return err
		}
	} else {
		if len(r.Findings) == 0 {
			_, _ = fmt.Fprintf(w, "ready for %s\n", term.Sanitize(cmp.Or(r.Env, "an unnamed environment")))
		}
		for _, f := range r.Findings {
			_, _ = fmt.Fprintf(w, "%s %s: %s\n", f.Severity, f.Code, term.Sanitize(f.Message))
		}
	}
	if !r.OK {
		return errDeployCheck
	}
	return nil
}

// oneRunnerFinding warns when a cron.OnOneRunner job locks on a store its copies do
// not share. Only the built app knows its jobs.
func oneRunnerFinding[S any, P interface {
	*S
	Build() error
}](o Options[S]) []deployFinding {
	unshared := false
	err := withApp[S, P](o, func(a *S, built *core.Built, _ *manifest.Manifest) error {
		jobs, err := appJobs(a, built)
		unshared = slices.ContainsFunc(jobs, func(j cron.Job) bool { return j.OnOneRunner }) && !sharedLocks(built)
		return err
	})
	if err != nil {
		// The error may quote a value: route:list shows it.
		return []deployFinding{{Code: "deploy-cron", Severity: "warning", Message: "the cron jobs were not checked because the app does not start: run route:list to see why"}}
	}
	if !unshared {
		return nil
	}
	return []deployFinding{{Code: "deploy-cron", Severity: "warning", Message: "cron.OnOneRunner locks on the memory cache, so every copy of the app runs those jobs: set CACHE_DRIVER to a store they share"}}
}

func deployFindings(cfg Config, env *Env, cfgErr error, dotEnv bool) []deployFinding {
	var out []deployFinding
	add := func(severity, code, format string, args ...any) {
		out = append(out, deployFinding{Code: code, Severity: severity, Message: fmt.Sprintf(format, args...)})
	}
	vars, _, problems := envVars(env, cfgErr)
	for _, p := range problems {
		add("error", "deploy-config", "%s", p)
	}
	switch cfg.App.Env {
	case "production":
	case "":
		add("warning", "deploy-env", "APP_ENV is not set: set it to production where the app is deployed")
	default:
		add("warning", "deploy-env", "APP_ENV is %q, not production: check the configuration you deploy", cfg.App.Env)
	}
	if cfg.App.Version == "" {
		add("warning", "deploy-version", "APP_VERSION is not set: logs, OpenAPI and MCP cannot tell releases apart")
	}
	if dotEnv {
		var fromFile []string
		for _, v := range vars {
			if v.Source == ".env" {
				fromFile = append(fromFile, v.Name)
			}
		}
		if len(fromFile) > 0 {
			add("warning", "deploy-dotenv", "%s come from .env: production usually sets them in the process environment", strings.Join(fromFile, ", "))
		}
	}
	if cfg.CLI != nil && cfg.CLI.Yes {
		add("warning", "deploy-cli-yes", "CLI_YES skips every confirmation, such as before deleting data")
	}
	if h := cfg.HTTP; h != nil {
		host, _, err := net.SplitHostPort(cmp.Or(h.Addr, "127.0.0.1:8080"))
		if err == nil && (host == "localhost" || net.ParseIP(host).IsLoopback()) {
			add("warning", "deploy-addr", "HTTP listens on the loopback address only, unreachable from outside the host or container: set HTTP_ADDR, such as :8080")
		}
		if h.Docs != nil {
			add("warning", "deploy-docs", "the interactive OpenAPI docs are enabled: anyone who reaches the server can browse and call the API")
		}
		if h.CrossOrigin == nil {
			add("warning", "deploy-csrf", "HTTP has no CrossOrigin protection: browsers can send unsafe requests from other sites; set web.Config.CrossOrigin")
		}
		if h.ReadTimeout == web.NoTimeout {
			add("warning", "deploy-timeouts", "HTTP_READ_TIMEOUT is disabled: slow clients can hold connections open")
		}
		if h.IdleTimeout == web.NoTimeout {
			add("warning", "deploy-timeouts", "HTTP_IDLE_TIMEOUT is disabled: idle keep-alive connections are never closed")
		}
	}
	if m := cfg.MCP; m != nil && m.Path != "" && m.Path != "-" && cfg.HTTP != nil {
		if len(m.AllowedHosts) == 0 {
			add("warning", "deploy-hosts", "MCP over HTTP accepts loopback Host headers only, so requests through a public name are rejected: set MCP_ALLOWED_HOSTS")
		}
		if !m.RequireInitialize {
			add("warning", "deploy-mcp-init", "MCP over HTTP answers tools/call before initialize: set MCP_REQUIRE_INITIALIZE=true")
		}
	}
	if s := cfg.WS; s != nil && s.Path != "-" && cfg.HTTP != nil {
		if len(s.AllowedHosts) == 0 {
			add("warning", "deploy-hosts", "WebSocket accepts loopback Host headers only, so connections through a public name are rejected: set WS_ALLOWED_HOSTS")
		}
		if s.IdleTimeout == ws.NoTimeout {
			add("warning", "deploy-timeouts", "the WebSocket IdleTimeout is disabled: silent connections are never closed")
		}
		if s.WriteTimeout == ws.NoTimeout {
			add("warning", "deploy-timeouts", "the WebSocket WriteTimeout is disabled: a client that stops reading holds a goroutine forever")
		}
	}
	for _, m := range registered() {
		if c, ok := cfg.sections[m.config()]; ok {
			for _, msg := range m.deploy(c) {
				add("warning", "deploy-module", "%s: %s", m.name(), msg)
			}
		}
	}
	slices.SortStableFunc(out, func(a, b deployFinding) int { // errors first
		return cmp.Compare(boolRank(a.Severity != "error"), boolRank(b.Severity != "error"))
	})
	if out == nil {
		out = []deployFinding{}
	}
	return out
}

func boolRank(b bool) int {
	if b {
		return 1
	}
	return 0
}
