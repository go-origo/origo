package queue

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/go-origo/origo/core"
	db "github.com/go-origo/origo/database"
	"github.com/go-origo/origo/internal/commit"
	"github.com/go-origo/origo/internal/drivers"
)

// The values of Config.Driver.
const (
	driverDatabase = "database"
	driverSync     = "sync"
	driverDiscard  = "discard"
)

// engine is what a driver does with checked jobs: stored, leased, or inline.
type engine interface {
	// insert takes all of rs or none, with the transaction of ctx.
	insert(ctx context.Context, rs []ready) error
	// work runs the jobs of the queues until ctx is canceled or o says so.
	work(ctx context.Context, o workOptions) error
	sizes(ctx context.Context) ([]Size, error)
	failed(ctx context.Context, limit int) ([]FailedJob, error)
	retry(ctx context.Context, in RetryInput) (RetryOutput, error)
	delete(ctx context.Context, which selection) (int64, error)
	// pause stops a queue, or resumes it.
	pause(ctx context.Context, queue string, on bool) error
	startBatch(ctx context.Context, b batch) error
	findBatch(ctx context.Context, id string) (BatchStatus, error)
	cancelBatch(ctx context.Context, id string) error
	pruneBatches(ctx context.Context, olderThan time.Duration) (int64, error)
}

// state is the module state of one app.
type state struct {
	cfg    Config // Driver is empty until pickEngine
	engine engine
	closer io.Closer       // of a store that a driver opened
	auto   bool            // pickEngine chose sync
	about  string          // the engine, for Describe
	jobs   map[string]*job // nil without the channel
	built  *core.Built
}

func newState(cfg Config) (*state, error) {
	st := &state{cfg: cfg, about: cfg.Driver}
	d, err := cfg.driver()
	switch {
	case err != nil:
		return nil, err
	case cfg.Store != nil:
		st.engine, st.about = &leased{st: st, store: cfg.Store}, "custom store"
	case d != nil:
		store, err := d.Open(cfg.URL, cfg.Prefix)
		if err != nil {
			return nil, fmt.Errorf("QUEUE_URL: %w", err)
		}
		st.engine = &leased{st: st, store: store}
		st.closer, _ = store.(io.Closer)
	case cfg.Driver == driverSync || cfg.Driver == driverDiscard:
		st.engine = &inline{st: st, discard: cfg.Driver == driverDiscard}
	default:
		st.engine = &stored{st: st}
	}
	return st, nil
}

// driver returns the one of Drivers that c selects, nil for a built-in one or Store.
func (c Config) driver() (*Driver, error) {
	if c.Store != nil {
		return nil, nil
	}
	switch c.Driver {
	case "", driverDatabase, driverSync, driverDiscard:
		return nil, nil
	}
	for i, d := range c.Drivers {
		if d.Name != c.Driver {
			continue
		}
		if c.URL == "" {
			return nil, fmt.Errorf("QUEUE_DRIVER is %s but QUEUE_URL is not set", d.Name)
		}
		return &c.Drivers[i], nil
	}
	return nil, fmt.Errorf("QUEUE_DRIVER is unknown: use database, sync or discard, or %s", drivers.Import("queue", c.Driver, "redis"))
}

// pickEngine settles an empty Config.Driver, once ctx reaches the database module.
func (st *state) pickEngine(ctx context.Context) error {
	if _, ok := st.engine.(*stored); !ok {
		return nil
	}
	c, err := database(ctx)
	switch {
	case err == nil:
		c.Release()
		st.about = "database on " + query{postgres: "PostgreSQL", sqlite: "SQLite"}.of(c)
	case !errors.Is(err, db.ErrNotConfigured):
		return err
	case st.cfg.Driver == "":
		st.engine, st.auto, st.about = &inline{st: st}, true, "sync, without a database"
	case st.cfg.fake == nil: // a test that records the jobs needs no database
		return errors.New("queue: QUEUE_DRIVER=database needs the default connection of origo/database: set DATABASE_URL and its driver")
	}
	return nil
}

// query is a statement, or a part of one, that the dialects spell differently.
type query struct{ postgres, sqlite string }

func (q query) of(c commit.SQL) string {
	if c.Postgres {
		return q.postgres
	}
	return q.sqlite
}

// On SQLite a time is the text River writes: UTC with milliseconds, as datetime's.
var (
	now        = query{postgres: "now()", sqlite: "datetime('now', 'subsec')"}
	secondsAgo = query{postgres: "now() - $1 * interval '1 second'", sqlite: "datetime('now', 'subsec', '-' || $1 || ' seconds')"}
	// A transaction of SQLite holds the write lock of the database from its start.
	forUpdate = query{postgres: " FOR UPDATE"}
)
