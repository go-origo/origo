package origo

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"

	"github.com/go-origo/origo/core"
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
// bad value or a failed Start fails New and Run, never the first call.
type Module[C, T any] struct {
	// Name is lowercase letters and digits. Upper-cased with "_", it prefixes the
	// module's environment variables.
	Name string
	// Default is the configuration before the environment and Configure.
	Default C
	// Env reads the module's variables; names are relative to the module prefix. It may be nil.
	Env func(cfg *C, env *Env)
	// Start validates the final configuration and returns the state commands use.
	Start func(cfg C) (T, error)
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

func (r *Registered[C, T]) name() string         { return r.m.Name }
func (r *Registered[C, T]) config() reflect.Type { return reflect.TypeFor[C]() }
func (r *Registered[C, T]) start(cfg any) (any, error) {
	return r.m.Start(*cfg.(*C))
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
	config() reflect.Type
	defaults(env *Env) any
	start(cfg any) (any, error)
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

// startModules starts every module with its final configuration. The values are
// keyed by module, for Registered.From.
func startModules(cfg *Config) (map[any]any, error) {
	mods := registered()
	values := make(map[any]any, len(mods))
	var errs []error
	for _, m := range mods {
		v, err := m.start(cfg.sections[m.config()])
		if err != nil {
			errs = append(errs, fmt.Errorf("origo: %s: %w", m.name(), err))
			continue
		}
		values[m] = v
	}
	return values, errors.Join(errs...)
}
