// Package search searches the models of origo/database: on the app's own
// database by default, and in Meilisearch when the environment says so, with
// the same code.
//
// The search tags of a model say what a search matches, filters and sorts by:
//
//	type Post struct {
//		ID        int64
//		Title     string `search:"text,weight=3"`
//		SKU       string `search:"prefix"`
//		AuthorID  int64  `search:"filterable"`
//		CreatedAt time.Time `search:"sortable"`
//	}
//
// The options are:
//
//   - text: a string that contains the terms;
//   - prefix: a string that starts with them;
//   - weight=N: how much a match in the field counts, 1 by default;
//   - filterable: Where accepts the column;
//   - sortable: OrderBy accepts it.
//
// The key needs no tag to filter or sort. Bootstrap lists the models, next to
// db.Config.Models, and commands search with their ctx:
//
//	origo.Section[search.Config](cfg).Models = []search.Model{search.Of[models.Post]()}
//
//	posts, err := search.Query[models.Post](in.Q).
//		Where(db.Eq("author_id", in.Author)).
//		Paginate(ctx, db.Page(in.Page, 20))
//
// A model may limit what a search finds, for every engine, with a method that
// adds conditions, not an order or a limit:
//
//	func (Post) SearchIndexed(q model.Builder[Post]) model.Builder[Post] {
//		return q.Where(db.Eq("published", true))
//	}
//
// # Engines
//
// SEARCH_DRIVER names the engine:
//
//   - database, the default, needs nothing: a search is a query of the model's
//     table, where one text field contains all the terms as typed, ignoring
//     case, and the newest key comes first. It ignores weights, and it reads the
//     whole table for a text field, so it suits tables up to some thousands of
//     rows. SQLite ignores the case of ASCII letters only;
//   - discard finds and keeps nothing;
//   - the name of one of Config.Drivers, such as origo/database/search/meilisearch,
//     which keeps an index, ranks by relevance and forgives typos. It reads the
//     address in SEARCH_URL.
//
// An app that shares its engine with another sets SEARCH_PREFIX, which starts
// the name of each index.
//
// # Keeping an index
//
// The writes of one model (model.Create, CreateMany, Save, Update, Upsert,
// Delete, Restore and so on) update its index once the transaction commits: the
// row is read again under a lock of origo/cache, so the last of two concurrent
// writes wins. Several instances of an app need a cache driver they share for
// that. A rollback indexes nothing. When the engine fails, the write stands and
// the error is logged with the key. The engine has SEARCH_TIMEOUT, 3 seconds by
// default, to accept a write, or 500 rows of a CreateMany, and 30 seconds for all
// the work after the commit of a transaction: the rows it did not get to are
// logged too. A search that takes longer than SEARCH_TIMEOUT fails with
// ErrUnavailable.
//
// Bulk writes, such as model.Query[T]().Update, do not: call Sync after them.
//
// A search loads the rows it found from the database, with the conditions of
// Where, so an index that is behind never shows a deleted row, an old value or
// a row that no longer passes, but a page may then hold fewer rows than its size,
// and the total of Paginate may count rows that it leaves out.
//
// The commands of Console create, fill and delete the
// indexes. After a deployment that changes a search tag, run search:index, and
// search:import when a field was added.
//
// Tests replace the engine with origo/database/search/searchtest.
package search

import (
	"context"
	"errors"
	"fmt"
	"io"
	"reflect"
	"strings"
	"time"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/internal/drivers"
)

// The built-in values of Config.Driver.
const (
	// Database searches the tables of the models.
	Database = "database"
	// Discard finds and keeps nothing.
	Discard = "discard"
)

// Driver opens an engine. Driver packages, such as
// origo/database/search/meilisearch, export one; importing them adds it to
// Config.Drivers.
type Driver struct {
	// Name is the SEARCH_DRIVER value that selects the driver.
	Name string
	// Open returns the engine at url, without connecting: inspection commands
	// such as route:list open it too. Its error must not quote url. An Engine
	// that is also an io.Closer is closed with the app.
	Open func(url string) (Engine, error)
	// Validate checks url without side effects, so that New, env:check and
	// deploy:check report a bad SEARCH_URL before any Start. Its error must not
	// quote url. Nil checks nothing.
	Validate func(url string) error
	// Deploy returns deploy:check warnings for a valid url, such as an address
	// without TLS. They must not quote url. Nil warns about nothing.
	Deploy func(url string) []string
}

// RegisterDriver adds d to the Config.Drivers of every app of the program, and returns d. A
// driver package calls it, so that importing the package is enough:
//
//	var Driver = search.RegisterDriver(search.Driver{...})
func RegisterDriver(d Driver) Driver {
	return drivers.Register(d, func(c *Config) *[]Driver { return &c.Drivers })
}

// Config is the search module configuration. Override it in bootstrap with
// origo.Section[search.Config](cfg).
type Config struct {
	// Driver is the engine (SEARCH_DRIVER): Database, the default, Discard, or
	// the name of one of Drivers.
	Driver string
	// URL is the address Drivers connect to (SEARCH_URL), such as
	// https://:KEY@search.example.com. The built-in engines ignore it.
	URL string
	// Prefix starts the name of each index (SEARCH_PREFIX), to keep apps that
	// share an engine apart: letters, digits, - and _.
	Prefix string
	// Timeout is how long an engine may take to answer a search or to accept a
	// write (SEARCH_TIMEOUT), 3 seconds by default. The commands of Console wait
	// longer, and the database engine has no limit of its own.
	Timeout time.Duration
	// Models are the models the app searches; see Of.
	Models []Model
	// Drivers are the drivers Driver may name besides Database and Discard.
	// Importing the package of one adds it. Append one of the app's own, which
	// replaces an imported one with its name.
	Drivers []Driver
	// Engine replaces Driver with an engine of your own. Whoever sets it closes
	// it.
	Engine Engine
}

var module = origo.Register(origo.Module[Config, *state]{
	Name:    "search",
	Default: Config{Driver: Database, Timeout: 3 * time.Second},
	Env: func(c *Config, env *origo.Env) {
		c.Driver = env.String("DRIVER", c.Driver)
		c.URL = env.String("URL", c.URL)
		c.Prefix = env.String("PREFIX", c.Prefix)
		c.Timeout = env.Duration("TIMEOUT", c.Timeout)
	},
	Validate: func(c Config) error {
		_, err := declare(c)
		if c.Timeout <= 0 {
			err = errors.Join(err, errors.New("SEARCH_TIMEOUT must be positive"))
		}
		if c.Engine != nil {
			return err
		}
		d, derr := pick(c)
		if derr == nil && d != nil && d.Validate != nil {
			derr = d.Validate(c.URL)
		}
		return errors.Join(err, derr)
	},
	Start: start,
	Stop: func(_ context.Context, s *state) error {
		if s.closer == nil {
			return nil
		}
		return s.closer.Close()
	},
	Deploy: func(c Config) []string {
		if c.Engine != nil {
			return nil
		}
		if c.Driver == Discard {
			return []string{"SEARCH_DRIVER is discard: searches find nothing"}
		}
		if d, err := pick(c); err == nil && d != nil && d.Deploy != nil {
			return d.Deploy(c.URL)
		}
		return nil
	},
	Describe: func(s *state) string { return s.name },
})

type state struct {
	name string
	// engine is nil for the database engine, which queries the tables.
	engine Engine
	closer io.Closer
	prefix string
	models []*index
	byType map[reflect.Type]*index
}

// keeps reports whether the engine holds an index to keep up to date.
func (s *state) keeps() bool {
	_, discards := s.engine.(discard)
	return s.engine != nil && !discards
}

func (s *state) bound(timeout time.Duration) {
	if s.keeps() {
		s.engine = bounded{s.engine, timeout}
	}
}

func pick(c Config) (*Driver, error) {
	names := []string{Database, Discard}
	for i, d := range c.Drivers {
		if d.Name == c.Driver && d.Name != "" {
			if d.Open == nil {
				return nil, fmt.Errorf("the driver %q has a nil Open", d.Name)
			}
			return &c.Drivers[i], nil
		}
		names = append(names, d.Name)
	}
	if c.Driver == Database || c.Driver == Discard {
		return nil, nil
	}
	return nil, fmt.Errorf("SEARCH_DRIVER must be one of %s, or %s", strings.Join(names, ", "), drivers.Import("database/search", c.Driver, "meilisearch"))
}

func start(c Config) (*state, error) {
	models, err := declare(c)
	if err != nil {
		return nil, err
	}
	s := &state{name: c.Driver, engine: c.Engine, prefix: c.Prefix, models: models, byType: make(map[reflect.Type]*index, len(models))}
	for _, ix := range models {
		s.byType[ix.Model] = ix
	}
	if c.Engine != nil {
		s.name = "custom"
		s.bound(c.Timeout)
		return s, nil
	}
	d, err := pick(c)
	switch {
	case err != nil:
		return nil, err
	case d != nil:
		if s.engine, err = d.Open(c.URL); err != nil {
			return nil, err
		}
		s.closer, _ = s.engine.(io.Closer)
		s.bound(c.Timeout)
	case c.Driver == Discard:
		s.engine = discard{}
	}
	return s, nil
}

// of returns the state of the app of ctx and its index of t.
func of(ctx context.Context, t reflect.Type) (*state, *index, error) {
	s, err := module.From(ctx)
	if err != nil {
		return nil, nil, err
	}
	ix, ok := s.byType[t]
	if !ok {
		return nil, nil, invalid("%s is not searchable: add search.Of[%[1]s]() to search.Config.Models in bootstrap", t)
	}
	return s, ix, nil
}
