package origo

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/channel"
	"github.com/go-origo/origo/internal/drivers"
	"github.com/go-origo/origo/internal/manifest"
	"github.com/go-origo/origo/internal/observe"
	"github.com/go-origo/origo/web"
)

// Module describes a package that origo configures and starts for every app, such
// as origo/hash. The package registers it once, from a package-level variable, so
// importing the package is all an app does to use it:
//
//	var module = origo.Register(origo.Module[Config, *Hasher]{
//		Name:    "hash",
//		Default: Config{Rounds: 12},
//		Env:     func(c *Config, env *origo.Env) { c.Rounds = env.Int("ROUNDS", c.Rounds) },
//		Start:   newHasher,
//	})
//
//	func Make(ctx context.Context, password string) (string, error) {
//		h, err := module.From(ctx)
//		if err != nil {
//			return "", err
//		}
//		return h.make(password)
//	}
//
// New and Run configure each module from Default, then the environment (HASH_ROUNDS,
// after Options.EnvPrefix), then Options.Configure through Section, and start it. A
// bad value or a failed Start fails New and Run, never the first call. So does a
// variable in the .env file that carries the module's prefix but that neither Env
// nor Configure reads, such as a misspelled HASH_ROUDS. Variables of the process
// environment are not checked, since other programs share them.
type Module[C, T any] struct {
	// Name is lowercase letters and digits. Upper-cased with "_", it prefixes the
	// module's environment variables.
	Name string
	// Default is the configuration before the environment and Configure.
	Default C
	// Env reads the module's variables; names are relative to the module prefix. It may be nil.
	Env func(cfg *C, env *Env)
	// Defaults runs after Env and Configure and before Validate, with the app's
	// final AppConfig, so that a module fills in what depends on the app, such as
	// its address or its environment. It may be nil.
	Defaults func(cfg *C, app AppConfig)
	// Validate checks the final configuration without side effects: no
	// connection, file or goroutine. New and Run call it for every module before
	// any Start, and env:check and deploy:check report its errors without
	// starting anything. Its errors must never quote a value. It may be nil.
	Validate func(cfg C) error
	// Start returns the state commands use from the final configuration, which
	// Validate accepted. When it fails, it releases whatever it acquired itself.
	Start func(cfg C) (T, error)
	// Setup binds commands of the module's own, such as a background job that delivers
	// what the module queues. It runs once per app, after the Setup of the app's
	// extensions and before Routes, with the state Start returned. Its commands are
	// outside every branch of the app, and OnBuild hooks see them too. An error fails
	// New and Run. It may be nil.
	Setup func(app *core.App, state T) error
	// Stop releases the state Start returned. It may be nil. It runs once per app,
	// in reverse start order: from Core.Close, after origo.Run's Run returns, or
	// when a later Start, Routes or Build fails during New.
	Stop func(ctx context.Context, state T) error
	// Middleware returns HTTP middleware the module needs on every request, such as
	// origo/session's: it runs inside web.Config.Middleware, around the routes and
	// the mounted handlers, on apps with an HTTP channel. That of a module with a
	// Logger runs outside web.Config.Middleware instead, so that it also sees the
	// requests the app's own middleware answers. It may be nil.
	Middleware func(state T) func(http.Handler) http.Handler
	// Mounts returns handlers the module serves on apps with an HTTP channel, such as
	// the files of origo/drive's local disks. A route or mount of the app on the same
	// path, or on one beneath it, wins over one. Build fails for a route such as
	// GET /{a}/{b}, which would hide some of its paths, and for two modules on one
	// path. It may be nil.
	Mounts func(state T) []web.Mount
	// Deploy reports what the final configuration lacks for production, one
	// message each, for deploy:check: such as a database URL without TLS. It
	// runs without Start, and its messages must never quote a value. It may be nil.
	Deploy func(cfg C) []string
	// Uses says in a few words what the final configuration selects, such as the
	// mail driver, for deploy:check to show without a Start. It must never include a
	// secret, and is "" for a configuration that selects nothing valid. It may be nil.
	Uses func(cfg C) string
	// Describe summarizes the started state in a few words for about, such as
	// the database driver and host. about calls it once the app is built. It must
	// never include a secret: no password, key or token. It may be nil.
	Describe func(state T) string
	// Report returns a function that receives every error the app reports, after the log
	// line and Config.Errors.Report, such as the one of an error tracker. ctx is that of
	// Errors.Report. Both functions may be nil.
	Report func(state T) func(ctx context.Context, err error)
	// Observe returns an observer of the app's HTTP requests, commands and SQL
	// statements, such as one that traces them. The observers of several modules
	// nest in module order. Its type is internal, so only origo's own modules can
	// set it. It may be nil, and so may the observer.
	Observe func(state T) observe.Observer
	// Logger returns the logger that Run passes to slog.SetDefault once every
	// module started, as origo/log's. New never changes the default. A logger that
	// Configure or a Start took from slog before, with slog.Default or slog.With,
	// does not use it. A module with a Logger stops after the others, so that
	// their last lines are not lost, and two of them fail New and Run. It may be nil.
	Logger func(state T) *slog.Logger
}

// Registered is a registered module. Its From method returns the module's state
// for the app running in ctx.
type Registered[C, T any] struct{ m Module[C, T] }

// From returns the module's state for the app whose invocation, or HTTP request in
// web.Config.Middleware, ctx belongs to. It fails for any other ctx, such as
// context.Background.
func (r *Registered[C, T]) From(ctx context.Context) (T, error) {
	v, ok := core.AppValue(ctx, r)
	if !ok {
		var zero T
		return zero, fmt.Errorf("origo: %s: ctx is not from a command of an origo app", r.m.Name)
	}
	return v.(T), nil
}

// Of returns the module's state for app, the *core.App an extension's Setup
// receives, so that the extension checks at build time that the module it relies
// on is configured.
func (r *Registered[C, T]) Of(app interface{ AppValue(key any) (any, bool) }) (T, error) {
	v, ok := app.AppValue(r)
	if !ok {
		var zero T
		return zero, fmt.Errorf("origo: %s: the app was not created by origo.New or origo.Run", r.m.Name)
	}
	return v.(T), nil
}

func (r *Registered[C, T]) name() string         { return r.m.Name }
func (r *Registered[C, T]) config() reflect.Type { return reflect.TypeFor[C]() }
func (r *Registered[C, T]) start(cfg any) (any, error) {
	return r.m.Start(*cfg.(*C))
}

func (r *Registered[C, T]) setup(app *core.App, state any) error {
	if r.m.Setup == nil {
		return nil
	}
	return r.m.Setup(app, state.(T))
}

func (r *Registered[C, T]) stopper(state any) func(context.Context) error {
	if r.m.Stop == nil {
		return nil
	}
	return func(ctx context.Context) error {
		if err := r.m.Stop(ctx, state.(T)); err != nil {
			return fmt.Errorf("origo: %s: stop: %w", r.m.Name, err)
		}
		return nil
	}
}

func (r *Registered[C, T]) derive(cfg any, app AppConfig) {
	drivers.Settle(cfg.(*C))
	if r.m.Defaults != nil {
		r.m.Defaults(cfg.(*C), app)
	}
}

func (r *Registered[C, T]) validate(cfg any) error {
	if r.m.Validate == nil {
		return nil
	}
	return r.m.Validate(*cfg.(*C))
}

func (r *Registered[C, T]) middleware(state any) func(http.Handler) http.Handler {
	if r.m.Middleware == nil {
		return nil
	}
	return r.m.Middleware(state.(T))
}

func (r *Registered[C, T]) mounts(state any) []web.Mount {
	if r.m.Mounts == nil {
		return nil
	}
	return r.m.Mounts(state.(T))
}

func (r *Registered[C, T]) describe(state any) string {
	if r.m.Describe == nil {
		return ""
	}
	return r.m.Describe(state.(T))
}

func (r *Registered[C, T]) report(state any) func(context.Context, error) {
	if r.m.Report == nil {
		return nil
	}
	return r.m.Report(state.(T))
}

func (r *Registered[C, T]) observer(state any) observe.Observer {
	if r.m.Observe == nil {
		return nil
	}
	return r.m.Observe(state.(T))
}

func (r *Registered[C, T]) logger(state any) *slog.Logger {
	if r.m.Logger == nil {
		return nil
	}
	return r.m.Logger(state.(T))
}

func (r *Registered[C, T]) deploy(cfg any) []string {
	if r.m.Deploy == nil {
		return nil
	}
	return r.m.Deploy(*cfg.(*C))
}

func (r *Registered[C, T]) uses(cfg any) string {
	if r.m.Uses == nil {
		return ""
	}
	return r.m.Uses(*cfg.(*C))
}

// defaults returns Default with the module's environment variables applied.
func (r *Registered[C, T]) defaults(env *Env) any {
	c := r.m.Default
	drivers.Fill(&c)
	if r.m.Env != nil {
		r.m.Env(&c, env.WithPrefix(strings.ToUpper(r.m.Name)+"_"))
	}
	return &c
}

type module interface {
	name() string
	config() reflect.Type
	defaults(env *Env) any
	derive(cfg any, app AppConfig)
	start(cfg any) (any, error)
	setup(app *core.App, state any) error
	stopper(state any) func(context.Context) error
	validate(cfg any) error
	deploy(cfg any) []string
	uses(cfg any) string
	describe(state any) string
	middleware(state any) func(http.Handler) http.Handler
	report(state any) func(context.Context, error)
	mounts(state any) []web.Mount
	observer(state any) observe.Observer
	logger(state any) *slog.Logger
}

var registry struct {
	sync.Mutex
	modules []module
}

// Register adds m to every app that New and Run create from now on. Call it once,
// from a package-level variable. It panics on an invalid or repeated Name, a nil
// Start, or a configuration type another module already uses, since each is a bug
// in the module.
func Register[C, T any](m Module[C, T]) *Registered[C, T] {
	if !validModuleName(m.Name) {
		panic(fmt.Sprintf("origo: module name %q must be lowercase letters and digits", m.Name))
	}
	if m.Start == nil {
		panic(fmt.Sprintf("origo: module %s has no Start", m.Name))
	}
	r := &Registered[C, T]{m}
	registry.Lock()
	defer registry.Unlock()
	for _, o := range registry.modules {
		if o.name() == m.Name {
			panic(fmt.Sprintf("origo: module %s is registered twice", m.Name))
		}
		if o.config() == r.config() {
			panic(fmt.Sprintf("origo: modules %s and %s share the configuration type %v", o.name(), m.Name, r.config()))
		}
	}
	registry.modules = append(registry.modules, r)
	return r
}

func validModuleName(s string) bool {
	if s == "" || s[0] < 'a' || s[0] > 'z' {
		return false
	}
	for _, c := range []byte(s) {
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') {
			return false
		}
	}
	return true
}

func registered() []module {
	registry.Lock()
	defer registry.Unlock()
	return registry.modules
}

// Section returns the configuration of the registered module whose configuration
// type is C, for Options.Configure to change:
//
//	Configure: func(cfg *origo.Config, env *origo.Env) {
//		origo.Section[hash.Config](cfg).Rounds = 14
//	},
//
// The configurations of web, cli, mcp, ws and cron are sections too, when the Channels of
// the Options list the channel, not when Configure adds it:
//
//	origo.Section[web.Config](cfg).Middleware = middleware
//
// Outside Configure, or for a C no module registered, it returns a throwaway value
// and New and Run fail.
func Section[C any](cfg *Config) *C {
	if v, ok := cfg.sections[reflect.TypeFor[C]()]; ok {
		return v.(*C)
	}
	for _, own := range []any{cfg.http, cfg.cli, cfg.mcp, cfg.ws, cfg.cron} {
		if c, ok := own.(*C); ok {
			if c != nil {
				return c
			}
			cfg.errs = append(cfg.errs, fmt.Errorf("origo: Section[%v]: Channels does not list this channel", reflect.TypeFor[C]()))
			return new(C)
		}
	}
	cfg.errs = append(cfg.errs, fmt.Errorf("origo: Section[%v]: no module uses this configuration type", reflect.TypeFor[C]()))
	return new(C)
}

// readModules fills cfg.sections from each module's Default and the environment.
func readModules(cfg *Config, env *Env) {
	mods := registered()
	cfg.sections = make(map[reflect.Type]any, len(mods))
	for _, m := range mods {
		cfg.sections[m.config()] = m.defaults(env)
	}
}

// deriveModules runs every module's Defaults on its configuration.
func deriveModules(cfg *Config) {
	for _, m := range registered() {
		if c, ok := cfg.sections[m.config()]; ok {
			m.derive(c, cfg.AppConfig)
		}
	}
}

// validateModules runs every module's Validate on its final configuration, after those
// that depend on another module's have read it.
func validateModules(cfg *Config) error {
	migrated := false
	for _, c := range cfg.sections {
		if r, ok := c.(channel.ConfigReader); ok {
			r.ReadConfig(channel.Key{}, func(t reflect.Type) any {
				if t == reflect.TypeFor[Config]() {
					migrated = true
					return cfg
				}
				return cfg.sections[t]
			})
		}
	}
	var errs []error
	if !migrated && (cfg.Migrations != nil || cfg.Seeders != nil) {
		errs = append(errs, errors.New("origo: Migrations or Seeders is set, but nothing runs them: import github.com/go-origo/origo/database/migrate"))
	}
	for _, m := range registered() {
		if c, ok := cfg.sections[m.config()]; ok {
			if err := m.validate(c); err != nil {
				errs = append(errs, fmt.Errorf("origo: %s: %w", m.name(), err))
			}
		}
	}
	return errors.Join(errs...)
}

// unreadModuleVars fails for each variable of the .env file that carries a
// module's prefix but that nothing read: the module's Env or Configure.
func unreadModuleVars(env *Env) error {
	var errs []error
	for _, m := range registered() {
		prefix := env.key(strings.ToUpper(m.name()) + "_")
		var unread []string
		for k := range env.fromDot {
			if !strings.HasPrefix(k, prefix) {
				continue
			}
			if !env.seen.has(k) {
				unread = append(unread, k)
			}
		}
		if len(unread) == 0 {
			continue
		}
		slices.Sort(unread)
		read := env.seen.withPrefix(prefix)
		slices.Sort(read)
		known := "it reads no variables"
		if len(read) > 0 {
			known = "it reads " + strings.Join(read, ", ")
		}
		for _, k := range unread {
			errs = append(errs, fmt.Errorf("origo: .env %s: the %s module has no such variable (%s)", k, m.name(), known))
		}
	}
	return errors.Join(errs...)
}

// startModules starts every module with its final configuration. The values are
// keyed by module, for Registered.From, plus the app's close function under
// channel.CloseKey. When a Start fails, the modules that did start are stopped
// again and their errors are joined after the start failures. It adds the modules'
// HTTP middleware and mounts to cfg.http, and their Report hooks to that of cfg.Errors.
func startModules(cfg *Config) (map[any]any, *closer, error) {
	mods := registered()
	values := make(map[any]any, len(mods)+3)
	c := &closer{}
	// A panic in a Start keeps its identity; the modules already started
	// are stopped first.
	done := false
	defer func() {
		if !done {
			_ = c.unwind()
		}
	}()
	var errs []error
	var outer, middleware []func(http.Handler) http.Handler
	var mounts []web.Mount
	var observers []observe.Observer
	var loggerOf string
	reporters := channel.Reporters{Ignore: cfg.Errors.Ignore}
	if cfg.Errors.Report != nil {
		reporters.Report = append(reporters.Report, cfg.Errors.Report)
	}
	for _, m := range mods {
		v, err := m.start(cfg.sections[m.config()])
		if err != nil {
			errs = append(errs, fmt.Errorf("origo: %s: %w", m.name(), err))
			continue
		}
		values[m] = v
		if o := m.observer(v); o != nil {
			observers = append(observers, o)
		}
		c.modules = append(c.modules, func() moduleAbout { return moduleAbout{Name: m.name(), About: m.describe(v)} })
		stop, logger := m.stopper(v), m.logger(v)
		if logger != nil {
			if c.logger != nil {
				errs = append(errs, fmt.Errorf("origo: %s: %s already sets the default logger", m.name(), loggerOf))
			}
			c.logger, loggerOf = logger, m.name()
			if stop != nil {
				c.stops = slices.Insert(c.stops, 0, stop) // the first one stops last
			}
		} else if stop != nil {
			c.stops = append(c.stops, stop)
		}
		if report := m.report(v); report != nil {
			reporters.Report = append(reporters.Report, report)
		}
		if cfg.http != nil {
			switch mw := m.middleware(v); {
			case mw == nil:
			case logger != nil:
				outer = append(outer, mw)
			default:
				middleware = append(middleware, mw)
			}
			for _, mount := range m.mounts(v) {
				if !mounted(cfg.http.Mounts, mount.Path) {
					mount.Handler = channel.ModuleHandler{Handler: mount.Handler, Module: m.name()}
					mounts = append(mounts, mount)
				}
			}
		}
	}
	done = true
	if len(errs) > 0 {
		return nil, nil, errors.Join(append(errs, c.unwind())...)
	}
	// cfg.http is the app's own copy, but its slices may be the caller's.
	if len(outer)+len(middleware) > 0 {
		cfg.http.Middleware = slices.Concat(outer, cfg.http.Middleware, middleware)
	}
	if len(mounts) > 0 {
		cfg.http.Mounts = slices.Concat(cfg.http.Mounts, mounts)
	}
	if cfg.http != nil {
		for _, m := range cfg.http.Mounts {
			h, _ := m.Handler.(channel.ModuleHandler)
			c.mounts = append(c.mounts, &manifest.Mount{Path: m.Path, Module: h.Module})
		}
	}
	values[channel.CloseKey{}] = c.close
	if observers != nil {
		values[observe.Key{}] = observers
	}
	if cfg.Clock != nil {
		values[channel.ClockKey{}] = cfg.Clock
	}
	values[appConfigKey{}] = cfg.AppConfig
	values[channel.AppEnvKey{}] = cfg.Env
	values[channel.ReportersKey{}] = reporters
	c.app = cfg.AppConfig
	c.clock = cfg.Clock
	return values, c, nil
}

// mounted reports whether mounts has path, as "/files/" or as "/files/{path...}",
// which is the same pattern to http.ServeMux.
func mounted(mounts []web.Mount, path string) bool {
	return slices.ContainsFunc(mounts, func(m web.Mount) bool {
		own := m.Path
		if i := strings.LastIndex(own, "/{"); i >= 0 && strings.HasSuffix(own, "...}") {
			own = own[:i+1]
		}
		return own == path
	})
}

// setupModules runs every module's Setup with its state in values.
func setupModules(app *core.App, values map[any]any) error {
	var errs []error
	for _, m := range registered() {
		if v, ok := values[m]; ok {
			if err := m.setup(app, v); err != nil {
				errs = append(errs, fmt.Errorf("origo: %s: setup: %w", m.name(), err))
			}
		}
	}
	return errors.Join(errs...)
}

// moduleAbout is a started module as about shows it.
type moduleAbout struct {
	Name  string `json:"name"`
	About string `json:"about,omitzero"`
}

// closer owns the Stop calls of one app. close runs them once, in reverse start
// order, attempting every Stop even after a failure; later and concurrent callers
// get the first result. A panicking Stop does not skip the others; once they all
// ran, its panic is raised again to every caller.
type closer struct {
	// app is the final AppConfig, for the inspection commands: AppValue is not
	// promoted to an app type that embeds several extensions.
	app AppConfig
	// clock is Config.Clock, nil for the wall clock.
	clock func() time.Time
	// logger is the Logger of a module, nil without one.
	logger *slog.Logger
	// modules describe the started modules, in start order, for about, which calls
	// them once the app is built.
	modules []func() moduleAbout
	// mounts are the handlers of the HTTP channel that are no command, for route:list.
	mounts   []*manifest.Mount
	once     sync.Once
	stops    []func(context.Context) error
	err      error
	panicked any
}

func (c *closer) close(ctx context.Context) error {
	c.once.Do(func() {
		var errs []error
		for i := len(c.stops) - 1; i >= 0; i-- {
			func() {
				defer func() {
					if p := recover(); p != nil && c.panicked == nil {
						c.panicked = p
					}
				}()
				errs = append(errs, c.stops[i](ctx))
			}()
		}
		c.stops = nil
		c.err = errors.Join(errs...)
	})
	if c.panicked != nil {
		panic(c.panicked)
	}
	return c.err
}

// unwind stops the modules after a failed or panicking startup. A Stop that
// panics becomes an error instead of hiding the startup failure.
func (c *closer) unwind() (err error) {
	defer func() {
		if p := recover(); p != nil {
			err = errors.Join(c.err, fmt.Errorf("origo: a module Stop panicked: %v", p))
		}
	}()
	return c.close(context.Background())
}
