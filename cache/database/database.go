// Package database is the database driver of origo/cache: values, locks and
// limits live in a table of the app's origo/database, so every instance of the
// app shares them without another server:
//
//	origo.Section[cache.Config](cfg).Drivers = []cache.Driver{database.Driver}
//
// with CACHE_DRIVER=database. CACHE_URL names the table, cache by default, or
// app.cache. A migration creates it:
//
//	schema.Create(ctx, "cache", database.Table)
//
// Every statement runs outside the transaction of its ctx (db.Outside), so
// rolling back a db.Transaction undoes neither a lock taken in it, nor the calls
// a limit counted, nor a value stored. Each statement needs a free connection of
// the pool besides the one the transaction holds.
//
// A key over 255 bytes, or one PostgreSQL can't keep as text, is stored as its SHA-256.
//
// Expiry follows the clock of the database server, which every instance shares.
// Expired rows read as missing; Prune deletes them, from a cron job for example.
// It needs PostgreSQL: on another dialect, such as SQLite, every call fails
// with db.ErrUnsupported before any statement runs.
//
// It is a separate module, so that the cache module does not depend on the
// database packages.
package database

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/go-origo/origo/cache"
	db "github.com/go-origo/origo/database"
	"github.com/go-origo/origo/database/schema"
	"github.com/go-origo/origo/internal/dbmeta"
)

// Driver stores origo/cache in the table of the app's database that CACHE_URL
// names.
var Driver = cache.Driver{
	Name: "database",
	Validate: func(table string) error {
		_, err := open(table)
		return err
	},
	Open: func(table string) (cache.Store, error) {
		s, err := open(table)
		if err != nil {
			return nil, err
		}
		return s, nil
	},
}

// Table defines the driver's table, for schema.Create in a migration.
func Table(t *schema.Blueprint) {
	t.Text("key").Unique()
	t.Binary("value")
	t.Timestamp("expires_at")
	t.Index("expires_at")
}

// store is a cache.Store on one table, with its statements built once.
type store struct {
	get, put, add, swap, update, forget, forgetIf string
}

// live is the condition of a row that has not expired. clock_timestamp() is
// read at each statement, unlike now(), which stays at the start of a
// transaction.
const live = ` AND expires_at > clock_timestamp()`

// expires is the expiry $3 microseconds from now.
const expires = `clock_timestamp() + $3::float8 * interval '1 microsecond'`

func open(table string) (*store, error) {
	if table == "" {
		table = "cache"
	}
	t, err := quote(table)
	if err != nil {
		return nil, err
	}
	insert := `INSERT INTO ` + t + ` AS c (key, value, expires_at) VALUES ($1, $2, ` + expires +
		`) ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value, expires_at = EXCLUDED.expires_at`
	return &store{
		get: `SELECT value FROM ` + t + ` WHERE key = $1` + live,
		put: insert,
		// The conflict target locks the row, so of concurrent calls one inserts or
		// takes over the expired row and the others change nothing.
		add:      insert + ` WHERE c.expires_at <= clock_timestamp()`,
		swap:     `UPDATE ` + t + ` SET value = $2, expires_at = ` + expires + ` WHERE key = $1 AND value = $4` + live,
		update:   `UPDATE ` + t + ` SET value = $2 WHERE key = $1 AND value = $3` + live,
		forget:   `DELETE FROM ` + t + ` WHERE key = $1`,
		forgetIf: `DELETE FROM ` + t + ` WHERE key = $1 AND value = $2` + live,
	}, nil
}

// quote returns table, or schema.table, as quoted identifiers.
func quote(table string) (string, error) {
	parts := strings.SplitN(table, ".", 2)
	for _, part := range parts {
		if !dbmeta.ValidIdent(part) {
			// Never quote table: it comes from CACHE_URL.
			return "", errors.New("database: it must name the cache table, such as cache or app.cache")
		}
	}
	return `"` + strings.Join(parts, `"."`) + `"`, nil
}

// micros is ttl in the unit of timestamptz, rounded up so that a key never lives
// less than asked. Forever is 292 years, which timestamptz holds; a float8
// rounds it by less than a millisecond.
func micros(ttl time.Duration) float64 { return float64((ttl-1)/time.Microsecond + 1) }

// maxKey is the longest key stored as it is.
const maxKey = 255

// storedKey keeps out what PostgreSQL refuses, since clients often choose part of a key:
// one too long for the index, a NUL byte and invalid UTF-8. The keys of the cache package
// have value:, lock: or limit: in them, so none looks like a hash.
func storedKey(key string) string {
	if len(key) <= maxKey && utf8.ValidString(key) && !strings.Contains(key, "\x00") {
		return key
	}
	sum := sha256.Sum256([]byte(key))
	return "sha256:" + hex.EncodeToString(sum[:])
}

type row struct{ Value []byte }

// Get implements cache.Store.
func (s *store) Get(ctx context.Context, key string) ([]byte, bool, error) {
	if err := postgres(ctx); err != nil {
		return nil, false, err
	}
	var r row
	err := db.SelectOne(db.Outside(ctx), &r, s.get, storedKey(key))
	if errors.Is(err, db.ErrNotFound) {
		return nil, false, nil
	}
	return r.Value, err == nil, err
}

// Put implements cache.Store.
func (s *store) Put(ctx context.Context, key string, value []byte, ttl time.Duration) error {
	if err := postgres(ctx); err != nil {
		return err
	}
	_, err := db.Exec(db.Outside(ctx), s.put, storedKey(key), value, micros(ttl))
	return err
}

// CompareAndSwap implements cache.Store.
func (s *store) CompareAndSwap(ctx context.Context, key string, old, value []byte, ttl time.Duration) (bool, error) {
	if old == nil {
		return exec(ctx, s.add, storedKey(key), value, micros(ttl))
	}
	return exec(ctx, s.swap, storedKey(key), value, micros(ttl), old)
}

// Increment implements cache.Store: it reads the counter and swaps it, and tries
// again when another call changed it first.
//
// ponytail: a contended counter retries; one statement that parses the stored
// text in SQL is the upgrade if a hot key needs it.
func (s *store) Increment(ctx context.Context, key string, by int64, ttl time.Duration) (int64, error) {
	for {
		raw, ok, err := s.Get(ctx, key)
		if err != nil {
			return 0, err
		}
		var done bool
		sum := by
		if !ok {
			done, err = s.CompareAndSwap(ctx, key, nil, strconv.AppendInt(nil, by, 10), ttl)
		} else {
			n, perr := strconv.ParseInt(string(raw), 10, 64)
			sum = n + by
			if perr != nil || (by > 0 && sum < n) || (by < 0 && sum > n) {
				return 0, cache.ErrNotInteger
			}
			// An existing counter keeps its expiry.
			done, err = exec(ctx, s.update, storedKey(key), strconv.AppendInt(nil, sum, 10), raw)
		}
		if err != nil || done {
			return sum, err
		}
		if err := ctx.Err(); err != nil {
			return 0, err
		}
	}
}

// Forget implements cache.Store.
func (s *store) Forget(ctx context.Context, key string) error {
	if err := postgres(ctx); err != nil {
		return err
	}
	_, err := db.Exec(db.Outside(ctx), s.forget, storedKey(key))
	return err
}

// ForgetIf implements cache.Store.
func (s *store) ForgetIf(ctx context.Context, key string, value []byte) (bool, error) {
	return exec(ctx, s.forgetIf, storedKey(key), value)
}

// postgres fails unless the database of ctx is PostgreSQL, whose SQL (clock_timestamp,
// interval arithmetic) the statements use. Other errors surface from the statement.
func postgres(ctx context.Context) error {
	if d, err := db.DialectOf(ctx); err == nil && d != db.Postgres {
		return &db.Error{Kind: db.ErrUnsupported, Clause: "cache", Detail: "the database cache driver needs PostgreSQL, not " + d.String()}
	}
	return nil
}

// exec runs a statement outside the transaction of ctx and reports whether it
// changed a row.
func exec(ctx context.Context, query string, args ...any) (bool, error) {
	if err := postgres(ctx); err != nil {
		return false, err
	}
	res, err := db.Exec(db.Outside(ctx), query, args...)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// Prune deletes the expired rows of table and returns how many it deleted. Run
// it now and then, such as from a daily cron job: expired rows only take space.
func Prune(ctx context.Context, table string) (int64, error) {
	t, err := quote(table)
	if err != nil {
		return 0, err
	}
	if err := postgres(ctx); err != nil {
		return 0, err
	}
	res, err := db.Exec(db.Outside(ctx), `DELETE FROM `+t+` WHERE expires_at <= clock_timestamp()`)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}
