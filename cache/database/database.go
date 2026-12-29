// Package database is the database driver of origo/cache: values, locks and
// limits live in a table of the app's origo/database, so every instance of the
// app shares them without another server:
//
//	import _ "github.com/go-origo/origo/cache/database" // in bootstrap
//
// with CACHE_DRIVER=database. CACHE_URL names the table, cache by default, or
// app.cache. A migration creates it:
//
//	{Name: "2026_01_01_000000_create_cache_table", Run: database.CreateTable}
//
// It works on PostgreSQL and SQLite, on the default connection also with a ctx of
// db.Connection. Expired rows read as missing, and writes delete them about once an
// hour, so no scheduled task is needed; Prune deletes them right away. The two differ
// in a db.Transaction and in their clock:
//
//   - On PostgreSQL every statement runs outside the transaction of its ctx
//     (db.Outside), so a rollback undoes neither a lock taken in it, nor the calls a
//     limit counted, nor a value stored. Each statement needs a free connection of
//     the pool besides the one the transaction holds. Expiry follows the clock of the
//     database server, which every instance shares.
//   - On SQLite, which has one writer at a time, a statement outside the transaction
//     would wait for it, so it joins it: a rollback also undoes the lock, the count or
//     the value. Take a lock before the transaction it protects, and release it after.
//     Hit fails in a transaction, since a failed login that rolls back would not be
//     counted: count the limit before it. Nobody else can write until the transaction
//     ends, so a call that counts a limit, such as one behind Throttle, waits for it and
//     fails after the busy_timeout of the database, 5 seconds: keep transactions short.
//     As every statement of a transaction, the calls run one at a time: not
//     from several goroutines, nor while a cursor of the transaction is read. Expiry
//     follows the clock of the app (core.Now), to the millisecond.
//
// A key over 255 bytes, or one PostgreSQL can't keep as text, is stored as its SHA-256.
//
// It is a separate module, so that the cache module does not depend on the
// database packages.
package database

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/go-origo/origo/cache"
	"github.com/go-origo/origo/core"
	db "github.com/go-origo/origo/database"
	"github.com/go-origo/origo/database/schema"
	"github.com/go-origo/origo/internal/commit"
	"github.com/go-origo/origo/internal/dbmeta"
)

// Driver stores origo/cache in the table of the app's database that CACHE_URL
// names.
var Driver = cache.RegisterDriver(cache.Driver{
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
})

// CreateTable creates the table cache in a migration. For another name use
// schema.Create(ctx, name, Table).
func CreateTable(ctx context.Context) error {
	d, err := db.DialectOf(ctx)
	if err != nil {
		return err
	}
	if d == db.SQLite {
		return schema.Create(ctx, "cache", func(t *schema.Blueprint) { columns(t, t.BigInteger) })
	}
	return schema.Create(ctx, "cache", Table)
}

// DropTable drops the table cache in a migration.
func DropTable(ctx context.Context) error { return schema.Drop(ctx, "cache") }

// Table defines the driver's table, for schema.Create in a migration. On SQLite it
// works like the one of CreateTable: expires_at holds milliseconds there, although
// Table declares a timestamp.
func Table(t *schema.Blueprint) { columns(t, t.Timestamp) }

func columns(t *schema.Blueprint, expiry func(name string) *schema.Column) {
	t.Text("key").Unique()
	t.Binary("value")
	expiry("expires_at")
	t.Index("expires_at")
}

// store is a cache.Store on one table, with its statements built once.
type store struct {
	postgres, sqlite statements
	// pruned is when a write last deleted expired rows, in Unix seconds.
	pruned atomic.Int64
}

type statements struct {
	get, put, add, swap, update, forget, forgetIf string
	// prune deletes the expired rows, on SQLite up to pruneBatch of them; pruneSome
	// always deletes up to pruneBatch.
	prune, pruneSome string
}

func open(table string) (*store, error) {
	if table == "" {
		table = "cache"
	}
	t, err := quote(table)
	if err != nil {
		return nil, err
	}
	s := &store{
		// clock_timestamp() is read at each statement, unlike now(), which stays at
		// the start of a transaction. $3 is a ttl in microseconds.
		postgres: build(t, `clock_timestamp() + $3::float8 * interval '1 microsecond'`,
			func(int) string { return `clock_timestamp()` }),
		// $3 is the expiry; the time of the call is the last parameter.
		sqlite: build(t, `$3`, func(n int) string { return "$" + strconv.Itoa(n) }),
	}
	s.postgres.prune = `DELETE FROM ` + t + ` WHERE expires_at <= clock_timestamp()`
	expired := `SELECT key FROM ` + t + ` WHERE expires_at <= `
	limit := ` LIMIT ` + strconv.Itoa(pruneBatch)
	// Locking the rows keeps one that another call renews meanwhile. now() can use the
	// index, unlike clock_timestamp().
	s.postgres.pruneSome = `DELETE FROM ` + t + ` WHERE key = ANY(ARRAY(` + expired + `now()` + limit + ` FOR UPDATE SKIP LOCKED))`
	s.sqlite.prune = `DELETE FROM ` + t + ` WHERE key IN (` + expired + `$1` + limit + `)`
	s.sqlite.pruneSome = s.sqlite.prune
	return s, nil
}

// build writes the statements on t. expires is the expiry of a written row, and now
// the time to compare with, given the number of a parameter that may hold it.
func build(t, expires string, now func(param int) string) statements {
	live := func(param int) string { return ` AND expires_at > ` + now(param) }
	insert := `INSERT INTO ` + t + ` AS c (key, value, expires_at) VALUES ($1, $2, ` + expires +
		`) ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value, expires_at = EXCLUDED.expires_at`
	return statements{
		get: `SELECT value FROM ` + t + ` WHERE key = $1` + live(2),
		put: insert,
		// The conflict target locks the row, so of concurrent calls one inserts or
		// takes over the expired row and the others change nothing.
		add:      insert + ` WHERE c.expires_at <= ` + now(4),
		swap:     `UPDATE ` + t + ` SET value = $2, expires_at = ` + expires + ` WHERE key = $1 AND value = $4` + live(5),
		update:   `UPDATE ` + t + ` SET value = $2 WHERE key = $1 AND value = $3` + live(4),
		forget:   `DELETE FROM ` + t + ` WHERE key = $1`,
		forgetIf: `DELETE FROM ` + t + ` WHERE key = $1 AND value = $2` + live(3),
	}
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

// call is one use of the store: the ctx its statements run with and the dialect's
// statements.
type call struct {
	ctx context.Context
	statements
	sqlite bool
}

func (s *store) call(ctx context.Context) (call, error) {
	ctx = db.Connection(ctx, "")
	d, err := db.DialectOf(ctx)
	if err != nil {
		return call{}, err
	}
	if d == db.SQLite {
		return call{ctx, s.sqlite, true}, nil
	}
	return call{db.Outside(ctx), s.postgres, false}, nil
}

// expiry is the parameter that makes a row live for ttl, rounded up so that a key
// never lives less than asked.
func (c call) expiry(ttl time.Duration) any {
	if c.sqlite {
		return core.Now(c.ctx).Add(ttl).Add(time.Millisecond - 1).UnixMilli()
	}
	// Forever is 292 years, which timestamptz holds; a float8 rounds it by less than
	// a millisecond.
	return float64((ttl-1)/time.Microsecond + 1)
}

// now adds the time to args for a statement that compares expiries: PostgreSQL
// reads its own clock.
func (c call) now(args ...any) []any {
	if c.sqlite {
		args = append(args, core.Now(c.ctx).UnixMilli())
	}
	return args
}

// CheckLimit implements the optional method that cache.Hit calls before it counts. On SQLite
// it refuses a transaction, whose rollback would undo the count.
func (s *store) CheckLimit(ctx context.Context) error {
	ctx = db.Connection(ctx, "")
	if d, err := db.DialectOf(ctx); err != nil || d != db.SQLite {
		return err
	}
	q, err := commit.AcquireSQL(ctx)
	if err != nil {
		return err
	}
	defer q.Release()
	if q.Tx != nil {
		return errors.New("cache: a rollback would undo the count of this limit: call cache.Hit before the transaction, as SQLite can't count outside it")
	}
	return nil
}

// exec runs a statement and returns how many rows it changed.
func (c call) exec(query string, args ...any) (int64, error) {
	res, err := db.Exec(c.ctx, query, args...)
	if err != nil {
		return 0, c.failed(err)
	}
	return res.RowsAffected()
}

// failed adds a hint to the error of a missing table, which names no table. SQLite
// has no SQLSTATE for it.
func (c call) failed(err error) error {
	noTable := "42P01"
	if c.sqlite {
		noTable = ""
	}
	e, ok := errors.AsType[*db.Error](err)
	if !ok || e.Kind != nil || e.SQLState != noTable || c.ctx.Err() != nil {
		return err
	}
	return fmt.Errorf("cache: the database store failed; does its table exist (see CreateTable of cache/database)? %w", err)
}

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

func (c call) get(key string) ([]byte, bool, error) {
	var r row
	err := db.SelectOne(c.ctx, &r, c.statements.get, c.now(key)...)
	if errors.Is(err, db.ErrNotFound) {
		return nil, false, nil
	}
	return r.Value, err == nil, c.failed(err)
}

func (s *store) compareAndSwap(c call, key string, old, value []byte, ttl time.Duration) (bool, error) {
	query, args := c.add, []any{key, value, c.expiry(ttl)}
	if old != nil {
		query, args = c.swap, append(args, old)
	}
	n, err := c.exec(query, c.now(args...)...)
	if n > 0 {
		s.prune(c)
	}
	return n > 0, err
}

// Get implements cache.Store.
func (s *store) Get(ctx context.Context, key string) ([]byte, bool, error) {
	c, err := s.call(ctx)
	if err != nil {
		return nil, false, err
	}
	return c.get(storedKey(key))
}

// Put implements cache.Store.
func (s *store) Put(ctx context.Context, key string, value []byte, ttl time.Duration) error {
	c, err := s.call(ctx)
	if err != nil {
		return err
	}
	if _, err := c.exec(c.put, storedKey(key), value, c.expiry(ttl)); err != nil {
		return err
	}
	s.prune(c)
	return nil
}

// CompareAndSwap implements cache.Store.
func (s *store) CompareAndSwap(ctx context.Context, key string, old, value []byte, ttl time.Duration) (bool, error) {
	c, err := s.call(ctx)
	if err != nil {
		return false, err
	}
	return s.compareAndSwap(c, storedKey(key), old, value, ttl)
}

// Increment implements cache.Store: it reads the counter and swaps it, and tries
// again when another call changed it first.
//
// ponytail: a contended counter retries; one statement that parses the stored
// text in SQL is the upgrade if a hot key needs it.
func (s *store) Increment(ctx context.Context, key string, by int64, ttl time.Duration) (int64, error) {
	c, err := s.call(ctx)
	if err != nil {
		return 0, err
	}
	key = storedKey(key)
	for {
		raw, ok, err := c.get(key)
		if err != nil {
			return 0, err
		}
		var done bool
		sum := by
		if !ok {
			done, err = s.compareAndSwap(c, key, nil, strconv.AppendInt(nil, by, 10), ttl)
		} else {
			n, perr := strconv.ParseInt(string(raw), 10, 64)
			sum = n + by
			if perr != nil || (by > 0 && sum < n) || (by < 0 && sum > n) {
				return 0, cache.ErrNotInteger
			}
			// An existing counter keeps its expiry.
			var changed int64
			changed, err = c.exec(c.update, c.now(key, strconv.AppendInt(nil, sum, 10), raw)...)
			done = changed > 0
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
	c, err := s.call(ctx)
	if err != nil {
		return err
	}
	_, err = c.exec(c.forget, storedKey(key))
	return err
}

// ForgetIf implements cache.Store.
func (s *store) ForgetIf(ctx context.Context, key string, value []byte) (bool, error) {
	c, err := s.call(ctx)
	if err != nil {
		return false, err
	}
	n, err := c.exec(c.forgetIf, c.now(storedKey(key), value)...)
	return n > 0, err
}

const (
	// pruneEvery is how often writes delete expired rows.
	pruneEvery = time.Hour
	// pruneBatch keeps a statement short, so that it delays neither the write it
	// follows nor other writers.
	pruneBatch = 1000
	// prunePause is when other writers of SQLite get their turn.
	prunePause = 10 * time.Millisecond
)

// prune deletes expired rows after the first write and then once an hour. While a full batch says that
// more are left, the next write goes on. The write does not depend on it, so an error
// waits for the next hour.
func (s *store) prune(c call) {
	now, last := core.Now(c.ctx).Unix(), s.pruned.Load()
	if now-last < int64(pruneEvery/time.Second) || !s.pruned.CompareAndSwap(last, now) {
		return
	}
	if n, err := c.exec(c.pruneSome, c.now()...); err == nil && n == pruneBatch {
		s.pruned.Store(last)
	}
}

// Prune deletes the expired rows of table and returns how many it deleted. Writes
// already do so about once an hour; use it to free their space right away.
func Prune(ctx context.Context, table string) (int64, error) {
	s, err := open(table)
	if err != nil {
		return 0, err
	}
	c, err := s.call(ctx)
	if err != nil {
		return 0, err
	}
	args := c.now()
	var total int64
	for {
		n, err := c.exec(c.prune, args...)
		total += n
		if err != nil || !c.sqlite || n < pruneBatch {
			return total, err
		}
		select {
		case <-ctx.Done():
			return total, ctx.Err()
		case <-time.After(prunePause):
		}
	}
}
