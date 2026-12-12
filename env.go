package origo

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/go-origo/origo/web"
)

const maxDotEnvBytes = 1 << 20 // 1 MiB

// Env reads environment variables from the process environment, a .env file, or
// an explicit map. Parse failures and missing required variables are collected
// and returned by Err.
type Env struct {
	vars    map[string]string
	fromDot map[string]string
	prefix  string
	errs    *[]error
}

// NewEnv returns an Env backed only by vars, ignoring the process environment
// and any .env file. Pass NewEnv(nil) to disable environment overrides in tests.
func NewEnv(vars map[string]string) *Env {
	errs := []error(nil)
	return &Env{
		vars: maps.Clone(vars),
		errs: &errs,
	}
}

// ReadEnv loads .env from dir (default "." when dir is empty) and overlays the
// process environment so process variables always win. A missing .env file is
// ignored; read or syntax errors are recorded and returned by Err.
func ReadEnv(dir string) *Env {
	if dir == "" {
		dir = "."
	}
	return readEnvFile(filepath.Join(dir, ".env"), true)
}

// ReadEnvFile loads a specific .env file and overlays the process environment
// so process variables always win. Unlike ReadEnv, a missing file records an
// error returned by Err.
func ReadEnvFile(path string) *Env {
	return readEnvFile(path, false)
}

func readEnvFile(path string, allowMissing bool) *Env {
	errs := []error(nil)
	e := &Env{
		vars: make(map[string]string),
		errs: &errs,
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
		prefix:  e.prefix,
		errs:    &errs,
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
	if e == nil || e.vars == nil {
		return "", false
	}
	v, ok := e.vars[e.key(name)]
	return v, ok
}

// String returns the variable's value when set and non-empty, otherwise fallback.
func (e *Env) String(name, fallback string) string {
	if v, ok := e.Lookup(name); ok && v != "" {
		return v
	}
	return fallback
}

// Require returns the variable's value when set and non-empty. Otherwise it
// records an error returned by Err and returns "".
func (e *Env) Require(name string) string {
	if v, ok := e.Lookup(name); ok && v != "" {
		return v
	}
	e.addErr(fmt.Errorf("origo: env %s is required", e.key(name)))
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
		e.addErr(fmt.Errorf("origo: env %s=%q: invalid integer", e.key(name), v))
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
		e.addErr(fmt.Errorf("origo: env %s=%q: invalid integer", e.key(name), v))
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
		e.addErr(fmt.Errorf("origo: env %s=%q: invalid boolean", e.key(name), v))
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
		e.addErr(fmt.Errorf("origo: env %s=%q: invalid duration", e.key(name), v))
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
		return &Env{prefix: prefix, errs: &errs}
	}
	if e.errs == nil {
		errs := []error(nil)
		e.errs = &errs
	}
	return &Env{
		vars:    e.vars,
		fromDot: e.fromDot,
		prefix:  e.prefix + prefix,
		errs:    e.errs,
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

	if cfg.HTTP != nil {
		cfg.HTTP.Addr = e.String("HTTP_ADDR", cfg.HTTP.Addr)
		cfg.HTTP.MaxBodyBytes = envPositiveInt64(e, "HTTP_MAX_BODY_BYTES", cfg.HTTP.MaxBodyBytes)
		cfg.HTTP.ReadHeaderTimeout = envPositiveDuration(e, "HTTP_READ_HEADER_TIMEOUT", cfg.HTTP.ReadHeaderTimeout)
		cfg.HTTP.ReadTimeout = envOptionalTimeout(e, "HTTP_READ_TIMEOUT", cfg.HTTP.ReadTimeout)
		cfg.HTTP.WriteTimeout = envOptionalTimeout(e, "HTTP_WRITE_TIMEOUT", cfg.HTTP.WriteTimeout)
		cfg.HTTP.IdleTimeout = envOptionalTimeout(e, "HTTP_IDLE_TIMEOUT", cfg.HTTP.IdleTimeout)
		cfg.HTTP.ShutdownTimeout = envPositiveDuration(e, "HTTP_SHUTDOWN_TIMEOUT", cfg.HTTP.ShutdownTimeout)
		cfg.HTTP.OpenAPIPath = e.String("HTTP_OPENAPI_PATH", cfg.HTTP.OpenAPIPath)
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
				e.addErr(fmt.Errorf("origo: env %s=%q: invalid timezone", e.key("CRON_LOCATION"), locName))
			} else {
				cfg.Cron.Location = loc
			}
		}
		cfg.Cron.Overlap = e.Bool("CRON_OVERLAP", cfg.Cron.Overlap)
	}
}

func envPositiveInt(e *Env, name string, fallback int) int {
	v, ok := e.Lookup(name)
	if !ok || v == "" {
		return fallback
	}
	n, err := strconv.Atoi(strings.TrimSpace(v))
	if err != nil {
		e.addErr(fmt.Errorf("origo: env %s=%q: invalid integer", e.key(name), v))
		return fallback
	}
	if n <= 0 {
		e.addErr(fmt.Errorf("origo: env %s=%q: must be positive", e.key(name), v))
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
		e.addErr(fmt.Errorf("origo: env %s=%q: invalid integer", e.key(name), v))
		return fallback
	}
	if n <= 0 {
		e.addErr(fmt.Errorf("origo: env %s=%q: must be positive", e.key(name), v))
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
		e.addErr(fmt.Errorf("origo: env %s=%q: invalid duration", e.key(name), v))
		return fallback
	}
	if d <= 0 {
		e.addErr(fmt.Errorf("origo: env %s=%q: duration must be positive", e.key(name), v))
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
		e.addErr(fmt.Errorf("origo: env %s=%q: invalid duration (use a Go duration or \"none\")", e.key(name), v))
		return fallback
	}
	if d <= 0 {
		e.addErr(fmt.Errorf("origo: env %s=%q: duration must be positive or \"none\"", e.key(name), v))
		return fallback
	}
	return d
}

func loadDotEnv(path string, allowMissing bool) (map[string]string, error) {
	f, err := os.Open(path) //nolint:gosec // path is an explicit application .env file
	if err != nil {
		if allowMissing && errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("origo: read %s: %w", path, err)
	}
	defer func() { _ = f.Close() }()

	data, err := io.ReadAll(io.LimitReader(f, maxDotEnvBytes+1))
	if err != nil {
		return nil, fmt.Errorf("origo: read %s: %w", path, err)
	}
	if len(data) > maxDotEnvBytes {
		return nil, fmt.Errorf("origo: %s exceeds %d bytes", path, maxDotEnvBytes)
	}
	return parseDotEnv(path, data)
}

func parseDotEnv(source string, data []byte) (map[string]string, error) {
	if bytes.IndexByte(data, 0) >= 0 {
		return nil, fmt.Errorf("origo: %s: contains NUL byte", source)
	}
	text := strings.TrimPrefix(string(data), "\uFEFF")
	text = strings.ReplaceAll(text, "\r\n", "\n")
	text = strings.ReplaceAll(text, "\r", "\n")

	out := make(map[string]string)
	var errs []error
	lineNo := 0
	for raw := range strings.SplitSeq(text, "\n") {
		lineNo++
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if rest, ok := stripExportPrefix(line); ok {
			line = rest
		}
		key, valRaw, ok := strings.Cut(line, "=")
		if !ok {
			errs = append(errs, fmt.Errorf("origo: %s:%d: missing '='", source, lineNo))
			continue
		}
		key = strings.TrimSpace(key)
		if !isValidEnvKey(key) {
			errs = append(errs, fmt.Errorf("origo: %s:%d: invalid variable name %q", source, lineNo, key))
			continue
		}
		val, err := parseDotEnvValue(valRaw)
		if err != nil {
			errs = append(errs, fmt.Errorf("origo: %s:%d: %w", source, lineNo, err))
			continue
		}
		out[key] = val
	}
	if len(errs) > 0 {
		return nil, errors.Join(errs...)
	}
	return out, nil
}

func stripExportPrefix(line string) (string, bool) {
	if !strings.HasPrefix(line, "export") || len(line) <= len("export") {
		return line, false
	}
	next := line[len("export")]
	if next != ' ' && next != '\t' {
		return line, false
	}
	return strings.TrimSpace(line[len("export"):]), true
}

func isValidEnvKey(k string) bool {
	if k == "" {
		return false
	}
	for i := range len(k) {
		c := k[i]
		letter := (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || c == '_'
		digit := c >= '0' && c <= '9'
		if i == 0 && !letter {
			return false
		}
		if !letter && !digit {
			return false
		}
	}
	return true
}

func parseDotEnvValue(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", nil
	}
	switch s[0] {
	case '\'':
		return parseSingleQuoted(s[1:])
	case '"':
		return parseDoubleQuoted(s[1:])
	default:
		return parseUnquoted(s), nil
	}
}

func parseSingleQuoted(s string) (string, error) {
	end := strings.IndexByte(s, '\'')
	if end < 0 {
		return "", errors.New("unterminated single quote")
	}
	rest := strings.TrimSpace(s[end+1:])
	if rest != "" && !strings.HasPrefix(rest, "#") {
		return "", fmt.Errorf("unexpected trailing text %q after closing quote", rest)
	}
	return s[:end], nil
}

func parseDoubleQuoted(s string) (string, error) {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '"':
			rest := strings.TrimSpace(s[i+1:])
			if rest != "" && !strings.HasPrefix(rest, "#") {
				return "", fmt.Errorf("unexpected trailing text %q after closing quote", rest)
			}
			return b.String(), nil
		case '\\':
			i++
			if i >= len(s) {
				return "", errors.New("unterminated escape sequence in double quote")
			}
			switch s[i] {
			case 'n':
				b.WriteByte('\n')
			case 'r':
				b.WriteByte('\r')
			case 't':
				b.WriteByte('\t')
			case '"', '\\', '$':
				b.WriteByte(s[i])
			default:
				b.WriteByte('\\')
				b.WriteByte(s[i])
			}
		default:
			b.WriteByte(s[i])
		}
	}
	return "", errors.New("unterminated double quote")
}

func parseUnquoted(s string) string {
	// Strip an inline "# comment" only when preceded by whitespace so values like "#38bdf8" stay intact.
	for i := 1; i < len(s); i++ {
		if s[i] == '#' && (s[i-1] == ' ' || s[i-1] == '\t') {
			return strings.TrimRight(s[:i], " \t")
		}
	}
	return s
}
