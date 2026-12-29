package cache

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"

	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/channel"
	"github.com/go-origo/origo/internal/drivers"
)

// ErrUnknownStore is returned by the methods of a Cache whose store the app does not
// have.
var ErrUnknownStore = errors.New("cache: unknown store")

// StoreConfig configures one named store in Config.Stores.
type StoreConfig struct {
	// Driver is Memory, Discard, Failover, which tries Config.Failover, or the name of
	// one of Config.Drivers. "" selects the driver with the name of the store.
	Driver string
	// URL is the address the driver connects to.
	URL string
	// Prefix starts every key. "" selects Config.Prefix, so two stores on one server
	// share their keys unless one has a prefix of its own. A Failover store takes none,
	// nor a URL or MaxEntries: those of the stores it tries apply.
	Prefix string
	// MaxEntries bounds the memory driver, as Config.MaxEntries does.
	MaxEntries int
	// Store replaces Driver with a store of your own. Whoever sets it closes it.
	Store Store
}

// Cache is one of the app's stores, with the functions of the package as methods.
// The zero value is the default store.
type Cache struct{ name string }

// Use returns the store called name: one of Config.Stores, Memory, Discard, or a driver
// that Config.Driver or Config.Failover names.
//
//	total, err := cache.Use("reports").Remember(ctx, "orders", time.Hour, countOrders)
//
// The methods of a store the app does not have return ErrUnknownStore.
func Use(name string) Cache { return Cache{name} }

// state returns the store of c in the app of ctx.
func (c Cache) state(ctx context.Context) (*state, error) {
	st, err := module.From(ctx)
	if err != nil {
		return nil, err
	}
	if c.name == "" {
		if st.discards {
			st.warn.Do(func() { warnDiscard(ctx) })
		}
		return st.state, nil
	}
	s, ok := st.named[c.name]
	if !ok {
		return nil, fmt.Errorf("%w %q: add it to CACHE_STORES", ErrUnknownStore, c.name)
	}
	return s, nil
}

// stores is the module's state in one app: the default store and the named ones.
type stores struct {
	*state
	named  map[string]*state
	opened []*state
	about  string

	discards bool // the default store is Discard
	warn     sync.Once
}

// warnDiscard says once that limits and locks do nothing, where that may be a mistake.
func warnDiscard(ctx context.Context) {
	if env, _ := core.AppValue(ctx, channel.AppEnvKey{}); env != "local" && env != "testing" {
		slog.WarnContext(ctx, "cache: CACHE_DRIVER is discard: it refuses no call over a limit, such as that of logins, and grants every lock")
	}
}

// source is where the configuration of a store comes from, for messages.
type source struct {
	setting string // what selects the driver, such as "CACHE_DRIVER is"
	prefix  string // of the variables that configure it, such as CACHE_
}

// resolve returns the configuration of the store called name, or of the default one for
// "". A name that is not in Stores is a driver, with the settings of the default store.
func (c *Config) resolve(name string) (StoreConfig, source) {
	if name == "" {
		return StoreConfig{c.Driver, c.URL, c.Prefix, c.MaxEntries, c.Store}, source{"CACHE_DRIVER is", "CACHE_"}
	}
	sc, ok := c.Stores[name]
	if !ok {
		return StoreConfig{Driver: name, URL: c.URL, Prefix: c.Prefix, MaxEntries: c.MaxEntries}, source{"CACHE_FAILOVER lists", "CACHE_"}
	}
	if sc.Driver == "" {
		sc.Driver = name
	}
	if sc.Prefix == "" {
		sc.Prefix = c.Prefix
	}
	prefix := "CACHE_" + strings.ToUpper(name) + "_"
	return sc, source{prefix + "DRIVER is", prefix}
}

// driver checks sc and returns the one of Drivers it selects: nil for a built-in one or
// StoreConfig.Store.
func (c *Config) driver(sc StoreConfig, from source) (*Driver, error) {
	if sc.MaxEntries < 0 {
		return nil, fmt.Errorf("%sMAX_ENTRIES is %d: use a positive number, or 0 for the default", from.prefix, sc.MaxEntries)
	}
	if sc.Store != nil {
		return nil, nil
	}
	names := []string{Memory, Discard, Failover}
	switch sc.Driver {
	case Memory, Discard, Failover:
		return nil, nil
	}
	for i, d := range c.Drivers {
		if d.Name != sc.Driver {
			names = append(names, d.Name)
			continue
		}
		if d.Validate != nil {
			if err := d.Validate(sc.URL); err != nil {
				return nil, fmt.Errorf("%sURL: %w", from.prefix, err)
			}
		} else if sc.URL == "" {
			return nil, fmt.Errorf("%s %s but %sURL is not set", from.setting, d.Name, from.prefix)
		}
		return &c.Drivers[i], nil
	}
	return nil, fmt.Errorf("%s %q: use one of %s, or %s", from.setting, sc.Driver, strings.Join(names, ", "), drivers.Import("cache", sc.Driver, "redis", "database"))
}

// usesFailover reports whether the default store or a named one tries Failover.
func (c *Config) usesFailover() bool {
	if c.Store == nil && c.Driver == Failover {
		return true
	}
	for _, sc := range c.Stores {
		if sc.Store == nil && sc.Driver == Failover {
			return true
		}
	}
	return false
}

// reserved are the settings of the default store: CACHE_URL_DRIVER would read as one.
var reserved = []string{"driver", "url", "prefix", "stores", Failover}

func checkStoreName(name string) error {
	if slices.Contains(reserved, name) {
		return fmt.Errorf("store name %q is reserved: choose another one", name)
	}
	if name == "" || len(name) > 32 || name[0] < 'a' || name[0] > 'z' ||
		strings.Trim(name, "abcdefghijklmnopqrstuvwxyz0123456789_") != "" {
		return fmt.Errorf("store name %q must be lower case letters, digits and _, starting with a letter, at most 32 bytes", name)
	}
	return nil
}

// validate checks the stores without opening them, so env:check and deploy:check
// report a bad CACHE_* value too.
func validate(cfg Config) error {
	_, err := cfg.driver(cfg.resolve(""))
	errs := []error{err}
	for _, name := range slices.Sorted(maps.Keys(cfg.Stores)) {
		err := checkStoreName(name)
		if err == nil {
			err = checkFailoverStore(name, cfg.Stores[name])
		}
		if err == nil {
			_, err = cfg.driver(cfg.resolve(name))
		}
		errs = append(errs, err)
	}
	if cfg.usesFailover() {
		errs = append(errs, checkFailover(cfg))
	}
	return errors.Join(errs...)
}

// checkFailoverStore refuses settings that a store with the driver Failover would ignore:
// without its prefix, for example, it shares its keys with the default store.
func checkFailoverStore(name string, sc StoreConfig) error {
	if sc.Store != nil || sc.Driver != Failover {
		return nil
	}
	var errs []error
	for _, s := range []struct {
		name string
		set  bool
	}{{"URL", sc.URL != ""}, {"PREFIX", sc.Prefix != ""}, {"MAX_ENTRIES", sc.MaxEntries != 0}} {
		if s.set {
			errs = append(errs, fmt.Errorf("CACHE_%s_%s has no effect with the driver failover: the stores of CACHE_FAILOVER have their own", strings.ToUpper(name), s.name))
		}
	}
	return errors.Join(errs...)
}

func checkFailover(cfg Config) error {
	if len(cfg.Failover) == 0 {
		return errors.New("CACHE_FAILOVER is not set: list the stores to try in order, such as redis,memory")
	}
	var errs []error
	for i, name := range cfg.Failover {
		if slices.Contains(cfg.Failover[:i], name) {
			errs = append(errs, fmt.Errorf("CACHE_FAILOVER lists %s twice", name))
			continue
		}
		sc, from := cfg.resolve(name)
		if sc.Store == nil && sc.Driver == Failover {
			errs = append(errs, fmt.Errorf("CACHE_FAILOVER is a loop: its store %q tries CACHE_FAILOVER again", name))
			continue
		}
		if _, ok := cfg.Stores[name]; ok {
			continue // checked with the other stores
		}
		if _, err := cfg.driver(sc, from); err != nil {
			errs = append(errs, fmt.Errorf("%w; add %s to CACHE_STORES to give it a CACHE_%s_URL of its own", err, name, strings.ToUpper(name)))
		}
	}
	return errors.Join(errs...)
}

func start(cfg Config) (_ *stores, err error) {
	st := &stores{named: map[string]*state{}}
	defer func() {
		if err != nil {
			err = errors.Join(err, stop(context.Background(), st))
		}
	}()
	chain := &failover{}
	open := func(name string) (*state, error) {
		s, err := openStore(cfg, name, chain)
		if err == nil {
			st.opened = append(st.opened, s)
		}
		return s, err
	}
	// ensure opens the store called name unless there is one.
	ensure := func(name string) error {
		if st.named[name] != nil {
			return nil
		}
		s, err := open(name)
		if err == nil {
			st.named[name] = s
		}
		return err
	}
	names := slices.Sorted(maps.Keys(cfg.Stores))
	for _, name := range names {
		if err := ensure(name); err != nil {
			return nil, err
		}
	}
	if st.state, err = open(""); err != nil {
		return nil, err
	}
	// The driver's name selects the default store too, also in CACHE_FAILOVER.
	if cfg.Store == nil && st.named[cfg.Driver] == nil {
		st.named[cfg.Driver] = st.state
	}
	if cfg.usesFailover() {
		for _, name := range cfg.Failover {
			if err := ensure(name); err != nil {
				return nil, err
			}
			chain.members = append(chain.members, &member{name: name, state: st.named[name]})
		}
	}
	for _, s := range st.opened {
		if s.store == Store(chain) {
			s.locks = chain.members[0].state
		}
	}
	// With Config.Store, only once CACHE_FAILOVER had the chance to open the driver.
	if st.named[cfg.Driver] == nil {
		st.named[cfg.Driver] = st.state
	}
	st.about = st.desc
	st.discards = cfg.Store == nil && cfg.Driver == Discard
	for i, name := range names {
		st.about += [...]string{"; ", ", "}[min(i, 1)] + name + ": " + st.named[name].desc
	}
	// Always there, as in Laravel.
	return st, errors.Join(ensure(Memory), ensure(Discard))
}

// openStore opens the store called name. chain is what the failover driver uses.
func openStore(cfg Config, name string, chain *failover) (*state, error) {
	sc, from := cfg.resolve(name)
	d, err := cfg.driver(sc, from)
	if err != nil {
		return nil, err
	}
	s := &state{
		store:        sc.Store,
		prefix:       sc.Prefix,
		desc:         sc.Driver,
		now:          clockOf(cfg.Now),
		flights:      map[string]*flight{},
		staleFlights: map[string]*flight{},
		refreshing:   map[string]context.CancelFunc{},
	}
	s.locks = s
	switch {
	case s.store != nil:
		s.desc = "custom"
	case d != nil:
		store, err := d.Open(sc.URL)
		if err != nil {
			return nil, fmt.Errorf("%sURL: %w", from.prefix, err)
		}
		s.store = store
		s.closer, _ = store.(io.Closer)
	case sc.Driver == Discard:
		s.store = discard{}
	case sc.Driver == Failover:
		// Each store of the chain has a prefix of its own.
		s.store, s.prefix = chain, ""
		s.desc = "failover(" + strings.Join(cfg.Failover, ",") + ")"
	default:
		if sc.MaxEntries == 0 {
			sc.MaxEntries = DefaultMaxEntries
		}
		s.store = newMemory(s.now, sc.MaxEntries)
	}
	return s, nil
}

func stop(_ context.Context, st *stores) error {
	for _, s := range st.opened {
		s.mu.Lock()
		s.stopping = true
		for _, cancel := range s.refreshing {
			cancel()
		}
		s.mu.Unlock()
	}
	for _, s := range st.opened {
		s.wg.Wait()
	}
	var errs []error
	for _, s := range st.opened {
		if s.closer != nil {
			errs = append(errs, s.closer.Close())
		}
	}
	return errors.Join(errs...)
}

func describe(st *stores) string { return st.about }

// deploy reports the memory store, which only fits an app that runs as one copy, and stores
// that do not do what the app asks of them.
func deploy(cfg Config) []string {
	var warns []string
	def, _ := cfg.resolve("")
	if def.Store == nil && def.Driver == Memory {
		warns = append(warns, "CACHE_DRIVER is memory: copies of the app do not share values, locks or limits, and each of them runs the cron.OnOneRunner jobs; set a store they share, unless the app runs as one copy")
	}
	names := append([]string{""}, slices.Sorted(maps.Keys(cfg.Stores))...)
	if cfg.usesFailover() {
		if len(cfg.Failover) > 0 {
			if first, _ := cfg.resolve(cfg.Failover[0]); first.Store == nil && first.Driver == Memory {
				warns = append(warns, "CACHE_FAILOVER starts with memory, which keeps the locks: instances do not share them, and each of them runs the cron.OnOneRunner jobs")
			}
		}
		for _, name := range cfg.Failover {
			if _, ok := cfg.Stores[name]; !ok {
				names = append(names, name)
			}
		}
	}
	for _, name := range names {
		if sc, from := cfg.resolve(name); sc.Store == nil && sc.Driver == Discard {
			warns = append(warns, from.setting+" discard: it keeps no value, grants every lock and refuses no call over a limit")
		}
	}
	return warns
}
