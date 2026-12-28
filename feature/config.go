package feature

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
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
	Store string
	// Stores are stores of your own that Store may name.
	Stores map[string]Store

	fake *seam.Fake
}

func init() { seam.Use = func(cfg any, f *seam.Fake) { cfg.(*Config).fake = f } }

var module = origo.Register(origo.Module[Config, *state]{
	Name:     "feature",
	Env:      func(c *Config, env *origo.Env) { c.Store = env.String("STORE", c.Store) },
	Validate: validate,
	Start:    start,
	Deploy: func(c Config) []string {
		if _, own := c.Stores[Memory]; c.Store != Memory || own {
			return nil
		}
		return []string{"FEATURE_STORE is memory: instances do not share the answers, and a restart loses them"}
	},
})

type state struct {
	store  Store        // nil for the default
	memory *MemoryStore // the default without a database
	flags  []Definition
	fake   *seam.Fake
}

func validate(c Config) error {
	_, err := start(c)
	return err
}

func start(c Config) (*state, error) {
	st := &state{memory: NewMemoryStore(), flags: defined(), fake: c.fake}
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
	case c.Store == "":
	case c.Store == Database:
		st.store = DatabaseStore{}
	case c.Store == Memory:
		st.store = st.memory
	default:
		names := append([]string{Database, Memory}, slices.Sorted(maps.Keys(c.Stores))...)
		errs = append(errs, fmt.Errorf("FEATURE_STORE names no store: use one of %s, or add it to Config.Stores", strings.Join(names, ", ")))
	}
	return st, errors.Join(append(errs, checkFlags(st.flags))...)
}

func (st *state) storeOf(ctx context.Context) Store {
	if st.store != nil {
		return st.store
	}
	if _, err := db.DialectOf(db.Connection(ctx, "")); errors.Is(err, db.ErrNotConfigured) {
		return st.memory
	}
	return DatabaseStore{}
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

// failed returns the error of a store: ErrUnavailable, unless the call ended or the app is
// set up wrong.
func failed(ctx context.Context, err error) error {
	switch {
	case ctx.Err() != nil:
		return err
	case errors.Is(err, db.ErrNotConfigured):
		return fmt.Errorf("feature: FEATURE_STORE is database, but the app has no default database: %w", err)
	case errors.Is(err, errNoTable):
		return err
	}
	e := &storeError{err}
	slog.ErrorContext(ctx, e.Error())
	return e
}
