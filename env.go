package origo

import (
	"cmp"
	"errors"
	"fmt"
	"maps"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-origo/origo/web"
)

// Env reads environment variables from the process environment, a .env file, or
// an explicit map. Parse failures and missing required variables are collected
// and returned by Err.
type Env struct {
	vars    map[string]string
	fromDot map[string]string
	// process is true when vars include the process environment, for env:check.
	process bool
	prefix  string
	errs    *[]error
	// seen holds every full name looked up, shared by the prefixed views, so New
	// can reject module variables of the .env file that nothing read.
	seen *lookups
}

// lookups records names under a lock: an Env used to be read-only, so callers may
// read one from several goroutines.
type lookups struct {
	mu    sync.Mutex
	names map[string]*varUse
}

// varUse is how the app read one variable, for env:check.
type varUse struct {
	required bool // read with Require
	invalid  bool // set to a value its reader rejected
}

func (l *lookups) add(name string) {
	l.mu.Lock()
	if l.names[name] == nil {
		l.names[name] = &varUse{}
	}
	l.mu.Unlock()
}

// mark changes the use of name, which add recorded first.
func (l *lookups) mark(name string, f func(*varUse)) {
	l.mu.Lock()
	if l.names[name] == nil {
		l.names[name] = &varUse{}
	}
	f(l.names[name])
	l.mu.Unlock()
}

// uses returns a copy of every recorded use.
func (l *lookups) uses() map[string]varUse {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make(map[string]varUse, len(l.names))
	for k, u := range l.names {
		out[k] = *u
	}
	return out
}

func (l *lookups) has(name string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	_, ok := l.names[name]
	return ok
}

// withPrefix returns the recorded names that start with prefix.
func (l *lookups) withPrefix(prefix string) []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []string
	for k := range l.names {
		if strings.HasPrefix(k, prefix) {
			out = append(out, k)
		}
	}
	return out
}

func newLookups() *lookups { return &lookups{names: map[string]*varUse{}} }

// NewEnv returns an Env backed only by vars, ignoring the process environment
// and any .env file. Pass NewEnv(nil) to disable environment overrides in tests.
func NewEnv(vars map[string]string) *Env {
	errs := []error(nil)
	return &Env{
		vars: maps.Clone(vars),
		errs: &errs,
		seen: newLookups(),
	}
}

// ReadEnv loads .env from dir (default "." when dir is empty) using the
// godotenv file format (comments, optional export prefix, '=' or ':'
// separators, single/double quotes including multiline values, and $VAR /
// ${VAR} expansion outside single quotes) and overlays the process environment
// so process variables always win. A missing .env file is ignored; read or
// syntax errors are recorded and returned by Err.
func ReadEnv(dir string) *Env {
	if dir == "" {
		dir = "."
	}
	return readEnvFile(filepath.Join(dir, ".env"), true)
}

// ReadEnvFile loads a specific .env file using the godotenv file format and
// overlays the process environment so process variables always win. Unlike
// ReadEnv, a missing file records an error returned by Err.
func ReadEnvFile(path string) *Env {
	return readEnvFile(path, false)
}

func readEnvFile(path string, allowMissing bool) *Env {
	errs := []error(nil)
	e := &Env{
		vars:    make(map[string]string),
		process: true,
		errs:    &errs,
		seen:    newLookups(),
	}
	dotVars, err := loadDotEnv(path, allowMissing)
	if err != nil {
		e.addErr(err)
	}
	if len(dotVars) > 0 {
		e.fromDot = dotVars
		maps.Copy(e.vars, dotVars)
	}
	for _, entry := range os.Environ() {
		if k, v, ok := strings.Cut(entry, "="); ok {
			e.vars[k] = v
		}
	}
	return e
}

// clone isolates the error slice and map so repeated New calls with the same
// Options do not mutate the caller's Env.
func (e *Env) clone() *Env {
	if e == nil {
		return NewEnv(nil)
	}
	var errs []error
	if e.errs != nil && len(*e.errs) > 0 {
		errs = append([]error(nil), (*e.errs)...)
	}
	return &Env{
		vars:    maps.Clone(e.vars),
		fromDot: maps.Clone(e.fromDot),
		process: e.process,
		prefix:  e.prefix,
		errs:    &errs,
		seen:    newLookups(),
	}
}

func (e *Env) key(name string) string {
	if e == nil || e.prefix == "" {
		return name
	}
	return e.prefix + name
}

func (e *Env) addErr(err error) {
	if e == nil || err == nil {
		return
	}
	if e.errs == nil {
		errs := []error{err}
		e.errs = &errs
		return
	}
	*e.errs = append(*e.errs, err)
}

// Lookup returns the raw value for name and whether the variable is set.
func (e *Env) Lookup(name string) (string, bool) {
	return e.Global(e.key(name))
}

// Global returns the raw value of the variable called exactly name, whatever
// prefix e adds, and whether it is set. A module reads with it a fixed list of
// standard names that other programs share, such as AWS_ACCESS_KEY_ID, so that
// they work from the .env file too. env:check lists them.
func (e *Env) Global(name string) (string, bool) {
	if e == nil {
		return "", false
	}
	if e.seen != nil {
		e.seen.add(name)
	}
	v, ok := e.vars[name]
	return v, ok
}

// String returns the variable's value when set and non-empty, otherwise fallback.
func (e *Env) String(name, fallback string) string {
	if v, ok := e.Lookup(name); ok && v != "" {
		return v
	}
	return fallback
}

// varError is a missing or invalid variable. Its message can quote the value, so
// env:check reports only Key.
type varError struct {
	Key    string
	Status string // "missing" or "invalid", as env:check shows it
	Err    error
}

func (e *varError) Error() string { return e.Err.Error() }
func (e *varError) Unwrap() error { return e.Err }

// invalid records err for the variable name, whose value its reader rejected.
func (e *Env) invalid(name string, err error) {
	key := e.key(name)
	if e != nil && e.seen != nil {
		e.seen.mark(key, func(u *varUse) { u.invalid = true })
	}
	e.addErr(&varError{key, "invalid", err})
}

// Invalid records err as the problem with the variable name, such as the URL of a client
// that Configure opens: New and Run fail with it, and env:check reports the variable. The
// message of err must not quote a secret. A nil err records nothing.
func (e *Env) Invalid(name string, err error) {
	if err != nil {
		e.invalid(name, fmt.Errorf("origo: env %s: %w", e.key(name), err))
	}
}

// source says where the value of the full name key comes from: "process", ".env"
// or "options" (Options.Env or With), or "" when it is not set.
func (e *Env) source(key string) string {
	v, ok := e.vars[key]
	if !ok {
		return ""
	}
	if e.process && lookupEnvIs(key, v) {
		return "process"
	}
	if dv, ok := e.fromDot[key]; ok && dv == v {
		return ".env"
	}
	return "options"
}

func lookupEnvIs(key, v string) bool {
	got, ok := os.LookupEnv(key)
	return ok && got == v
}

// Require returns the variable's value when set and non-empty. Otherwise it
// records an error returned by Err and returns "".
func (e *Env) Require(name string) string {
	if v, ok := e.Lookup(name); ok && v != "" {
		if e != nil && e.seen != nil {
			e.seen.mark(e.key(name), func(u *varUse) { u.required = true })
		}
		return v
	}
	key := e.key(name)
	if e != nil && e.seen != nil {
		e.seen.mark(key, func(u *varUse) { u.required = true })
	}
	e.addErr(&varError{key, "missing", fmt.Errorf("origo: env %s is required", key)})
	return ""
}

// Int parses a base-10 integer when name is set and non-empty, otherwise returns
// fallback. Invalid values record an error naming the variable.
func (e *Env) Int(name string, fallback int) int {
	v, ok := e.Lookup(name)
	if !ok || v == "" {
		return fallback
	}
	n, err := strconv.Atoi(strings.TrimSpace(v))
	if err != nil {
		e.invalid(name, fmt.Errorf("origo: env %s=%q: invalid integer", e.key(name), v))
		return fallback
	}
	return n
}

// Int64 parses a base-10 64-bit integer when name is set and non-empty, otherwise
// returns fallback. Invalid values record an error naming the variable.
func (e *Env) Int64(name string, fallback int64) int64 {
	v, ok := e.Lookup(name)
	if !ok || v == "" {
		return fallback
	}
	n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
	if err != nil {
		e.invalid(name, fmt.Errorf("origo: env %s=%q: invalid integer", e.key(name), v))
		return fallback
	}
	return n
}

// Bool parses a boolean (true/false, 1/0, yes/no, on/off) when name is set and
// non-empty, otherwise returns fallback. Invalid values record an error naming
// the variable.
func (e *Env) Bool(name string, fallback bool) bool {
	v, ok := e.Lookup(name)
	if !ok || v == "" {
		return fallback
	}
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "1", "t", "true", "yes", "on":
		return true
	case "0", "f", "false", "no", "off":
		return false
	default:
		e.invalid(name, fmt.Errorf("origo: env %s=%q: invalid boolean", e.key(name), v))
		return fallback
	}
}

// Duration parses a Go duration string (such as "30s" or "5m") when name is set
// and non-empty, otherwise returns fallback. Invalid values record an error
// naming the variable.
func (e *Env) Duration(name string, fallback time.Duration) time.Duration {
	v, ok := e.Lookup(name)
	if !ok || v == "" {
		return fallback
	}
	d, err := time.ParseDuration(strings.TrimSpace(v))
	if err != nil {
		e.invalid(name, fmt.Errorf("origo: env %s=%q: invalid duration", e.key(name), v))
		return fallback
	}
	return d
}

// List splits a comma-separated variable into trimmed non-empty values.
// It returns nil when the variable is unset or empty.
func (e *Env) List(name string) []string {
	v, ok := e.Lookup(name)
	if !ok || strings.TrimSpace(v) == "" {
		return nil
	}
	var out []string
	for part := range strings.SplitSeq(v, ",") {
		if s := strings.TrimSpace(part); s != "" {
			out = append(out, s)
		}
	}
	return out
}

// With returns a copy of e with vars overlaid on top of its existing variables.
func (e *Env) With(vars map[string]string) *Env {
	cp := e.clone()
	if cp.vars == nil && len(vars) > 0 {
		cp.vars = make(map[string]string, len(vars))
	}
	maps.Copy(cp.vars, vars)
	return cp
}

// WithPrefix returns a view of e that prepends prefix to every lookup name.
// Errors recorded through the returned view accumulate on the same Env.
func (e *Env) WithPrefix(prefix string) *Env {
	if e == nil {
		errs := []error(nil)
		return &Env{prefix: prefix, errs: &errs, seen: newLookups()}
	}
	if e.errs == nil {
		errs := []error(nil)
		e.errs = &errs
	}
	if e.seen == nil {
		e.seen = newLookups()
	}
	return &Env{
		vars:    e.vars,
		fromDot: e.fromDot,
		process: e.process,
		prefix:  e.prefix + prefix,
		errs:    e.errs,
		seen:    e.seen,
	}
}

// Export copies variables loaded from .env into the process environment for keys
// not already set in the process environment. Call it explicitly when third-party
// libraries read os.Getenv directly.
func (e *Env) Export() error {
	if err := e.Err(); err != nil {
		return err
	}
	if e == nil {
		return nil
	}
	for k, v := range e.fromDot {
		if _, exists := os.LookupEnv(k); exists {
			continue
		}
		if err := os.Setenv(k, v); err != nil {
			return fmt.Errorf("origo: export %s: %w", k, err)
		}
	}
	return nil
}

// Err returns all .env parse errors, invalid-value errors, and missing required
// variable errors recorded on e.
func (e *Env) Err() error {
	if e == nil || e.errs == nil || len(*e.errs) == 0 {
		return nil
	}
	return errors.Join(*e.errs...)
}

// applyEnv overrides enabled channel settings in cfg using e. Disabled channels
// (nil pointers) are never enabled or inspected.
func applyEnv(cfg *Config, e *Env) {
	if e == nil {
		return
	}
	cfg.App.Name = e.String("APP_NAME", cfg.App.Name)
	cfg.App.Version = e.String("APP_VERSION", cfg.App.Version)
	cfg.App.Description = e.String("APP_DESCRIPTION", cfg.App.Description)
	cfg.App.Env = e.String("APP_ENV", cfg.App.Env)
	cfg.App.URL = e.String("APP_URL", cfg.App.URL)
	cfg.App.FrontendURL = e.String("APP_FRONTEND_URL", cfg.App.FrontendURL)

	if cfg.HTTP != nil {
		cfg.HTTP.Addr = envHTTPAddr(e, cfg.HTTP.Addr)
		cfg.HTTP.MaxBodyBytes = envPositiveInt64(e, "HTTP_MAX_BODY_BYTES", cfg.HTTP.MaxBodyBytes)
		cfg.HTTP.ReadHeaderTimeout = envPositiveDuration(e, "HTTP_READ_HEADER_TIMEOUT", cfg.HTTP.ReadHeaderTimeout)
		cfg.HTTP.ReadTimeout = envOptionalTimeout(e, "HTTP_READ_TIMEOUT", cfg.HTTP.ReadTimeout)
		cfg.HTTP.WriteTimeout = envOptionalTimeout(e, "HTTP_WRITE_TIMEOUT", cfg.HTTP.WriteTimeout)
		cfg.HTTP.IdleTimeout = envOptionalTimeout(e, "HTTP_IDLE_TIMEOUT", cfg.HTTP.IdleTimeout)
		cfg.HTTP.ShutdownTimeout = envPositiveDuration(e, "HTTP_SHUTDOWN_TIMEOUT", cfg.HTTP.ShutdownTimeout)
		cfg.HTTP.OpenAPIPath = e.String("HTTP_OPENAPI_PATH", cfg.HTTP.OpenAPIPath)
		cfg.HTTP.Health = e.String("HTTP_HEALTH", cfg.HTTP.Health)
		if cfg.HTTP.Docs != nil && !e.Bool("HTTP_DOCS", true) {
			cfg.HTTP.Docs = nil
		}
		cfg.HTTP.DisableStartupMessage = e.Bool("HTTP_DISABLE_STARTUP_MESSAGE", cfg.HTTP.DisableStartupMessage)
	}

	if cfg.CLI != nil {
		cfg.CLI.Yes = e.Bool("CLI_YES", cfg.CLI.Yes)
		cfg.CLI.NoColor = e.Bool("CLI_NO_COLOR", cfg.CLI.NoColor)
	}

	if cfg.MCP != nil {
		cfg.MCP.Path = e.String("MCP_PATH", cfg.MCP.Path)
		if hosts := e.List("MCP_ALLOWED_HOSTS"); hosts != nil {
			cfg.MCP.AllowedHosts = hosts
		}
		if origins := e.List("MCP_ALLOWED_ORIGINS"); origins != nil {
			cfg.MCP.AllowedOrigins = origins
		}
		cfg.MCP.SessionTTL = envPositiveDuration(e, "MCP_SESSION_TTL", cfg.MCP.SessionTTL)
		cfg.MCP.MaxSessions = envPositiveInt(e, "MCP_MAX_SESSIONS", cfg.MCP.MaxSessions)
		cfg.MCP.MaxSessionsPerClient = envPositiveInt(e, "MCP_MAX_SESSIONS_PER_CLIENT", cfg.MCP.MaxSessionsPerClient)
		cfg.MCP.RequireInitialize = e.Bool("MCP_REQUIRE_INITIALIZE", cfg.MCP.RequireInitialize)
	}

	if cfg.WS != nil {
		cfg.WS.Path = e.String("WS_PATH", cfg.WS.Path)
		if hosts := e.List("WS_ALLOWED_HOSTS"); hosts != nil {
			cfg.WS.AllowedHosts = hosts
		}
		if origins := e.List("WS_ALLOWED_ORIGINS"); origins != nil {
			cfg.WS.AllowedOrigins = origins
		}
		cfg.WS.MaxMessageBytes = envPositiveInt64(e, "WS_MAX_MESSAGE_BYTES", cfg.WS.MaxMessageBytes)
		cfg.WS.MaxInFlight = envPositiveInt(e, "WS_MAX_IN_FLIGHT", cfg.WS.MaxInFlight)
		cfg.WS.IdleTimeout = envOptionalTimeout(e, "WS_IDLE_TIMEOUT", cfg.WS.IdleTimeout)
		cfg.WS.WriteTimeout = envOptionalTimeout(e, "WS_WRITE_TIMEOUT", cfg.WS.WriteTimeout)
	}

	if cfg.Cron != nil {
		if locName, ok := e.Lookup("CRON_LOCATION"); ok && locName != "" {
			loc, err := time.LoadLocation(strings.TrimSpace(locName))
			if err != nil {
				e.invalid("CRON_LOCATION", fmt.Errorf("origo: env %s=%q: invalid timezone", e.key("CRON_LOCATION"), locName))
			} else {
				cfg.Cron.Location = loc
			}
		}
		cfg.Cron.Overlap = e.Bool("CRON_OVERLAP", cfg.Cron.Overlap)
	}
}

// envHTTPAddr reads HTTP_ADDR or, without it, puts HTTP_HOST and the PORT a container
// platform sets in fallback. PORT alone never opens the app to the network, since the
// shell may have it for another program. It is the platform's name, so it has no
// EnvPrefix, and it counts only in the process environment: in a .env file it is often
// another program's.
func envHTTPAddr(e *Env, fallback string) string {
	if addr := e.String("HTTP_ADDR", ""); addr != "" {
		return addr
	}
	host := strings.Trim(strings.TrimSpace(e.String("HTTP_HOST", "")), "[]")
	port := envPlatformPort(e)
	if host == "" && port == "" {
		return fallback
	}
	h, p, err := net.SplitHostPort(cmp.Or(fallback, "127.0.0.1:8080"))
	if err != nil {
		return fallback // Build reports the address of the configuration
	}
	return net.JoinHostPort(cmp.Or(host, h), cmp.Or(port, p))
}

func envPlatformPort(e *Env) string {
	const name = "PORT"
	platform := *e
	platform.prefix = ""
	if platform.source(name) != "process" {
		return ""
	}
	v := strings.TrimSpace(platform.String(name, ""))
	if v == "" {
		return ""
	}
	port, err := strconv.ParseUint(v, 10, 16)
	if err != nil || port == 0 {
		platform.invalid(name, fmt.Errorf("origo: env %s=%q: must be a port from 1 to 65535", name, v))
		return ""
	}
	return strconv.FormatUint(port, 10)
}

func envPositiveInt(e *Env, name string, fallback int) int {
	v, ok := e.Lookup(name)
	if !ok || v == "" {
		return fallback
	}
	n, err := strconv.Atoi(strings.TrimSpace(v))
	if err != nil {
		e.invalid(name, fmt.Errorf("origo: env %s=%q: invalid integer", e.key(name), v))
		return fallback
	}
	if n <= 0 {
		e.invalid(name, fmt.Errorf("origo: env %s=%q: must be positive", e.key(name), v))
		return fallback
	}
	return n
}

func envPositiveInt64(e *Env, name string, fallback int64) int64 {
	v, ok := e.Lookup(name)
	if !ok || v == "" {
		return fallback
	}
	n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
	if err != nil {
		e.invalid(name, fmt.Errorf("origo: env %s=%q: invalid integer", e.key(name), v))
		return fallback
	}
	if n <= 0 {
		e.invalid(name, fmt.Errorf("origo: env %s=%q: must be positive", e.key(name), v))
		return fallback
	}
	return n
}

func envPositiveDuration(e *Env, name string, fallback time.Duration) time.Duration {
	v, ok := e.Lookup(name)
	if !ok || v == "" {
		return fallback
	}
	d, err := time.ParseDuration(strings.TrimSpace(v))
	if err != nil {
		e.invalid(name, fmt.Errorf("origo: env %s=%q: invalid duration", e.key(name), v))
		return fallback
	}
	if d <= 0 {
		e.invalid(name, fmt.Errorf("origo: env %s=%q: duration must be positive", e.key(name), v))
		return fallback
	}
	return d
}

func envOptionalTimeout(e *Env, name string, fallback time.Duration) time.Duration {
	v, ok := e.Lookup(name)
	if !ok || v == "" {
		return fallback
	}
	trimmed := strings.TrimSpace(v)
	switch strings.ToLower(trimmed) {
	case "none", "off":
		return web.NoTimeout
	}
	d, err := time.ParseDuration(trimmed)
	if err != nil {
		e.invalid(name, fmt.Errorf("origo: env %s=%q: invalid duration (use a Go duration or \"none\")", e.key(name), v))
		return fallback
	}
	if d <= 0 {
		e.invalid(name, fmt.Errorf("origo: env %s=%q: duration must be positive or \"none\"", e.key(name), v))
		return fallback
	}
	return d
}
