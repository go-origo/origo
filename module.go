package origo

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync"

	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/channel"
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
	// Start validates the final configuration and returns the state commands use.
	// When it fails, it releases whatever it acquired itself.
	Start func(cfg C) (T, error)
	// Stop releases the state Start returned. It may be nil. It runs once per app,
	// in reverse start order: from Core.Close, after origo.Run's Run returns, or
	// when a later Start, Routes or Build fails during New.
	Stop func(ctx context.Context, state T) error
	// Channel returns the channel the module adds to the app, such as the gRPC
	// server of origo/grpc, or nil for none. It may be nil. It runs after Start,
	// and the channel comes after the ones of Config.
	Channel func(state T) core.Channel
	// Foreign lists prefixes, relative to the module's, of variables that other
	// programs read, such as "GO_" for grpc-go's GRPC_GO_LOG_SEVERITY_LEVEL. New
	// does not reject them when they are in the .env file and nothing reads them.
	Foreign []string
}

// Registered is a registered module. Its From method returns the module's state
// for the app running in ctx.
type Registered[C, T any] struct{ m Module[C, T] }

// From returns the module's state for the app whose invocation ctx belongs to. It
// fails when ctx comes from outside an invocation, such as context.Background.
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

func (r *Registered[C, T]) foreign() []string { return r.m.Foreign }

func (r *Registered[C, T]) name() string         { return r.m.Name }
func (r *Registered[C, T]) config() reflect.Type { return reflect.TypeFor[C]() }
func (r *Registered[C, T]) start(cfg any) (any, error) {
	return r.m.Start(*cfg.(*C))
}

func (r *Registered[C, T]) channel(state any) core.Channel {
	if r.m.Channel == nil {
		return nil
	}
	return r.m.Channel(state.(T))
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

// defaults returns Default with the module's environment variables applied.
func (r *Registered[C, T]) defaults(env *Env) any {
	c := r.m.Default
	if r.m.Env != nil {
		r.m.Env(&c, env.WithPrefix(strings.ToUpper(r.m.Name)+"_"))
	}
	return &c
}

type module interface {
	name() string
	foreign() []string
	config() reflect.Type
	defaults(env *Env) any
	start(cfg any) (any, error)
	channel(state any) core.Channel
	stopper(state any) func(context.Context) error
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
// Outside Configure, or for a C no module registered, it returns a throwaway value
// and New and Run fail.
func Section[C any](cfg *Config) *C {
	if v, ok := cfg.sections[reflect.TypeFor[C]()]; ok {
		return v.(*C)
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

// unreadModuleVars fails for each variable of the .env file that carries a
// module's prefix but that nothing read, the module's Env or Configure, unless
// the module lists it as Foreign.
func unreadModuleVars(env *Env) error {
	var errs []error
	for _, m := range registered() {
		prefix := env.key(strings.ToUpper(m.name()) + "_")
		var unread []string
		for k := range env.fromDot {
			if !strings.HasPrefix(k, prefix) || slices.ContainsFunc(m.foreign(), func(f string) bool {
				return strings.HasPrefix(k, prefix+f)
			}) {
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
// channel.CloseKey. It also returns the channels the modules add. When a Start
// fails, the modules that did start are stopped again and their errors are
// joined after the start failures.
func startModules(cfg *Config) (map[any]any, *closer, []core.Channel, error) {
	mods := registered()
	values := make(map[any]any, len(mods)+2)
	var chans []core.Channel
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
	for _, m := range mods {
		v, err := m.start(cfg.sections[m.config()])
		if err != nil {
			errs = append(errs, fmt.Errorf("origo: %s: %w", m.name(), err))
			continue
		}
		values[m] = v
		if ch := m.channel(v); ch != nil {
			chans = append(chans, ch)
		}
		if stop := m.stopper(v); stop != nil {
			c.stops = append(c.stops, stop)
		}
	}
	done = true
	if len(errs) > 0 {
		return nil, nil, nil, errors.Join(append(errs, c.unwind())...)
	}
	values[channel.CloseKey{}] = c.close
	values[appConfigKey{}] = cfg.App
	return values, c, chans, nil
}

// closer owns the Stop calls of one app. close runs them once, in reverse start
// order, attempting every Stop even after a failure; later and concurrent callers
// get the first result. A panicking Stop does not skip the others; once they all
// ran, its panic is raised again to every caller.
type closer struct {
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
