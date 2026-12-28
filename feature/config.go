package feature

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"reflect"
	"slices"
	"strings"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/core"
	db "github.com/go-origo/origo/database"
	"github.com/go-origo/origo/feature/internal/seam"
	"github.com/go-origo/origo/internal/channel"
)

// The stores of the package, for Config.Store.
const (
	// Database is the DatabaseStore.
	Database = "database"
	// Memory is a MemoryStore of the app.
	Memory = "memory"
)

// Config is optional. Change it in bootstrap with origo.Section[feature.Config](cfg).
type Config struct {
	// Store keeps the answers (FEATURE_STORE): Database, Memory or the name of one of
	// Stores. By default it is Database, or Memory in an app without a default database.
	// Database there fails New and Run.
	Store string
	// Stores are stores of your own that Store may name.
	Stores map[string]Store

	fake       *seam.Fake
	noDatabase bool
}

// ReadConfig is called by origo.
func (c *Config) ReadConfig(_ channel.Key, of func(reflect.Type) any) {
	d, ok := of(reflect.TypeFor[db.Config]()).(*db.Config)
	c.noDatabase = !ok || d.URL == ""
}

func init() { seam.Use = func(cfg any, f *seam.Fake) { cfg.(*Config).fake = f } }

var module = origo.Register(origo.Module[Config, *state]{
	Name:     "feature",
	Env:      func(c *Config, env *origo.Env) { c.Store = env.String("STORE", c.Store) },
	Validate: validate,
	Start:    start,
	Deploy: func(c Config) []string {
		const loses = "instances do not share the answers, and a restart loses them"
		_, own := c.Stores[c.Store]
		switch {
		case own:
		case c.Store == Memory:
			return []string{"FEATURE_STORE is memory: " + loses}
		case c.Store == "" && c.noDatabase:
			return []string{"the store is memory, because the app has no default database: " + loses + "; set DATABASE_URL"}
		}
		return nil
	},
	Describe: func(st *state) string { return st.about },
})

type state struct {
	store Store
	about string // the name of store
	flags []Definition
	fake  *seam.Fake
}

func validate(c Config) error {
	_, err := start(c)
	return err
}

func start(c Config) (*state, error) {
	st := &state{about: c.Store, flags: defined(), fake: c.fake}
	var errs []error
	for _, name := range slices.Sorted(maps.Keys(c.Stores)) {
		if c.Stores[name] == nil {
			errs = append(errs, fmt.Errorf("Config.Stores[%q] is nil", name))
		}
	}
	own, found := c.Stores[c.Store]
	switch {
	case found:
		st.store = own
	case c.Store == Memory, c.Store == "" && c.noDatabase:
		st.store, st.about = NewMemoryStore(), Memory
	case c.Store == Database && c.noDatabase:
		errs = append(errs, errors.New("FEATURE_STORE is database, but the app has no default database: set DATABASE_URL"))
	case c.Store == Database, c.Store == "":
		st.store, st.about = DatabaseStore{}, Database
	default:
		names := append([]string{Database, Memory}, slices.Sorted(maps.Keys(c.Stores))...)
		errs = append(errs, fmt.Errorf("FEATURE_STORE names no store: use one of %s, or add it to Config.Stores", strings.Join(names, ", ")))
	}
	return st, errors.Join(append(errs, checkFlags(st.flags))...)
}

// memo returns the answers of the call ctx belongs to. Outside a call, such as in HTTP
// middleware, nothing is kept.
func (st *state) memo(ctx context.Context) *memo {
	if m, ok := core.CallMemory(channel.Key{}, ctx, st, func() any { return new(memo) }).(*memo); ok {
		return m
	}
	return new(memo)
}

// ErrUnavailable is returned when the store can't be read or written: 503 on HTTP,
// feature_unavailable. A command returns it without declaring it. The cause is logged.
var ErrUnavailable error = core.ChannelError(channel.Key{}, core.CategoryUnavailable, "feature_unavailable", "This feature is not available. Try again later.")

type storeError struct{ cause error }

// Error returns the cause, for logs.
func (e *storeError) Error() string { return "feature: the store failed: " + e.cause.Error() }

// Unwrap returns the public error, which the channels show, and the cause.
func (e *storeError) Unwrap() []error { return []error{ErrUnavailable, e.cause} }

// mistakes are the errors of the database that no retry fixes.
var mistakes = []error{errNoTable, db.ErrNotConfigured, db.ErrInvalidQuery, db.ErrTransactionEnded}

// failed returns the error of a store: ErrUnavailable, unless the call ended or the app made
// a mistake.
func failed(ctx context.Context, err error) error {
	if ctx.Err() != nil || slices.ContainsFunc(mistakes, func(m error) bool { return errors.Is(err, m) }) {
		return err
	}
	e := &storeError{err}
	slog.ErrorContext(ctx, e.Error())
	return e
}
