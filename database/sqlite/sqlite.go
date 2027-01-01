// Package sqlite is the SQLite driver of origo/database, on modernc.org/sqlite,
// a cgo-free translation of SQLite to Go. It is a separate module so the root
// module keeps no dependencies:
//
//	import _ "github.com/go-origo/origo/database/sqlite" // in bootstrap
//
// with DATABASE_URL set to one of:
//
//	sqlite:///var/lib/app/app.db   an absolute path
//	sqlite://storage/app.db        a path relative to the working directory
//	sqlite://:memory:              a new in-memory database
//
// Percent-encode the path where a URL needs it. A file database is created on
// first use, readable by its owner only (0600, as are its -wal and -shm
// files); its directory must exist. sqlite://:memory: gives each pool (the
// app's, or a named connection's) a database of its own, shared by every
// connection of the pool and by the migration pool on it, which lives until
// the pool is closed and unreachable: tests get a fresh, isolated database per
// app. deploy:check warns about an in-memory database.
//
// Only WAL, the default of a file database, lets a write run beside an open
// read. In memory, and with another journal_mode, a write waits for every open
// read: one made on the pool while a Cursor, or a stream fed by it, is open
// waits busy_timeout and fails with 40001. Read the rows first (Get, or Chunk,
// which closes each page before yielding it), or use a WAL file, also in a
// test: "sqlite://" + t.TempDir() + "/app.db".
//
// Every connection sets foreign_keys=ON, busy_timeout=5000 (milliseconds),
// case_sensitive_like=ON (LIKE matches case as on PostgreSQL), and turns off
// double-quoted string literals, so a misspelled "column" fails instead of
// reading as text. In WAL mode, synchronous defaults to NORMAL. A power
// loss or system crash can undo recent commits. Pass ?synchronous=full to
// fsync on every commit.
//
// Times are written as UTC text (2006-01-02 15:04:05.999999999-07:00), which
// sorts in time order, and read back as time.Time from timestamp columns.
// An expression such as max(at) or coalesce(at, ...) has no declared type,
// so its value comes back as that text and does not scan into a time.Time:
// select the column itself (ORDER BY at DESC LIMIT 1), or scan into a string
// and parse it with that layout.
//
// Every transaction begins IMMEDIATE, taking the database's write lock at
// BEGIN: SQLite has no row locks, and holding the lock for the whole
// transaction is what makes ForUpdate, ForShare and SkipLocked, which the
// module omits on SQLite, keep their guarantee. A BEGIN that cannot take the
// lock within busy_timeout fails as a retryable conflict (SQLSTATE 40001),
// which db.Attempts retries. SQLite allows one writer at a time, so a write on
// db.Outside(ctx) inside a transaction waits for that same transaction, and
// always fails with 40001 after busy_timeout: use db.AfterCommit instead.
//
// The URL takes these parameters, each at most once; any other fails:
//
//	busy_timeout   milliseconds to wait for a lock (default 5000)
//	journal_mode   wal (default), delete, truncate or persist; a memory
//	               database keeps its own journal
//	synchronous    off, normal, full or extra (default normal for WAL,
//	               full otherwise)
//
// SQLite errors keep their category: SQLState reports 23505 for unique and
// primary key violations (db.ErrConflict), 23503 for foreign keys, 23502 for
// NOT NULL, 23514 for CHECK and 40001 for SQLITE_BUSY. No global database/sql
// driver name is used: connections come from a private modernc Driver.
package sqlite

import (
	"context"
	"crypto/rand"
	"database/sql/driver"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"

	db "github.com/go-origo/origo/database"
)

// Driver connects origo/database to SQLite.
var Driver = db.RegisterDriver(db.Driver{
	Name:     "sqlite",
	Schemes:  []string{"sqlite"},
	Dialect:  db.SQLite,
	Connect:  connect,
	Check:    check,
	SQLState: sqlState,
})

// Memory is the URL of a new in-memory database.
const Memory = "sqlite://:memory:"

// drv opens every connection. A Driver of its own carries none of the
// functions or hooks other packages register on modernc's global one.
var drv = &sqlite.Driver{}

var errURL = errors.New("sqlite: invalid URL")

// target is a parsed URL.
type target struct {
	path   string // file path; empty for memory
	memory bool
	params url.Values
}

func parse(rawURL string) (target, error) {
	rest, ok := strings.CutPrefix(rawURL, "sqlite://")
	if !ok || strings.ContainsAny(rest, "#\x00") {
		return target{}, errURL
	}
	rawPath, rawQuery, _ := strings.Cut(rest, "?")
	path, err := url.PathUnescape(rawPath)
	if err != nil || path == "" || strings.ContainsRune(path, 0) {
		return target{}, errURL
	}
	q, err := url.ParseQuery(rawQuery)
	if err != nil {
		return target{}, errURL
	}
	t := target{path: path, memory: path == ":memory:", params: url.Values{}}
	if t.memory {
		t.path = ""
	}
	t.params.Set("_txlock", "immediate")
	t.params.Set("_foreign_keys", "1")
	t.params.Set("_busy_timeout", "5000")
	t.params.Set("_time_format", "sqlite")
	t.params.Set("_timezone", "UTC")
	t.params.Set("_dqs", "0")
	t.params.Set("_pragma", "case_sensitive_like(1)")
	if !t.memory {
		t.params.Set("_journal_mode", "WAL")
	}
	for key, vs := range q {
		if len(vs) != 1 {
			return target{}, errURL
		}
		v := strings.ToLower(vs[0])
		switch key {
		case "busy_timeout":
			n, err := strconv.ParseUint(v, 10, 31)
			if err != nil {
				return target{}, errURL
			}
			t.params.Set("_busy_timeout", strconv.FormatUint(n, 10))
		case "journal_mode":
			switch v {
			case "wal", "delete", "truncate", "persist":
			default:
				return target{}, errURL
			}
			if !t.memory {
				t.params.Set("_journal_mode", strings.ToUpper(v))
			}
		case "synchronous":
			switch v {
			case "off", "normal", "full", "extra":
			default:
				return target{}, errURL
			}
			t.params.Set("_synchronous", strings.ToUpper(v))
		default:
			return target{}, errURL
		}
	}
	if t.params.Get("_journal_mode") == "WAL" && !t.params.Has("_synchronous") {
		t.params.Set("_synchronous", "NORMAL")
	}
	return t, nil
}

// dsn is the modernc DSN of t, with the memdb name of an in-memory database.
func (t target) dsn(memName string) string {
	query := t.params.Encode()
	if t.memory {
		// The memdb VFS shares a database whose name starts with / among
		// the connections of the process, with real locking between them.
		return "file:/" + memName + "?vfs=memdb&" + query
	}
	return "file:" + (&url.URL{Path: t.path}).EscapedPath() + "?" + query
}

func check(rawURL string) error {
	_, err := parse(rawURL)
	return err
}

func connect(rawURL string) (driver.Connector, error) {
	t, err := parse(rawURL)
	if err != nil {
		return nil, err
	}
	busy, _ := strconv.Atoi(t.params.Get("_busy_timeout"))
	if !t.memory {
		return &connector{dsn: t.dsn(""), path: t.path, busy: time.Duration(busy) * time.Millisecond}, nil
	}
	k := &keeper{}
	c := &connector{dsn: t.dsn("origo-" + strings.ToLower(rand.Text())), busy: time.Duration(busy) * time.Millisecond, keep: k}
	// The database lives while one connection is open: k holds one until
	// the connector, and so every pool on it, is unreachable.
	runtime.AddCleanup(c, func(k *keeper) { k.close() }, k)
	return c, nil
}

type connector struct {
	dsn  string
	path string // file path; empty for memory
	busy time.Duration
	keep *keeper
}

func (c *connector) Connect(ctx context.Context) (driver.Conn, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if c.keep != nil {
		if err := c.keep.open(c.dsn); err != nil {
			return nil, err
		}
	}
	if c.path != "" {
		if err := createPrivate(c.path); err != nil {
			return nil, err
		}
	}
	return c.open(ctx)
}

// createPrivate creates the database file at path, readable by its owner
// only, if it does not exist: SQLite would create it 0644, and its -wal,
// -shm and -journal files take the mode of the database file. The database
// holds password hashes, sessions and tokens. An existing file keeps its mode.
// It reports a missing directory; any other error is left to SQLite's own
// open.
func createPrivate(path string) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600) //nolint:gosec // G304: path is the database file DATABASE_URL names
	switch {
	case err == nil:
		_ = f.Close()
	case errors.Is(err, fs.ErrNotExist):
		return fmt.Errorf("sqlite: the directory of the database file does not exist: %s", filepath.Dir(path))
	}
	return nil
}

// open opens a connection, trying again while it fails with SQLITE_BUSY
// for up to the busy timeout: connections that open a new file at once race
// to switch it to WAL, which fails at once instead of waiting.
func (c *connector) open(ctx context.Context) (driver.Conn, error) {
	deadline := time.Now().Add(c.busy)
	for {
		conn, err := drv.Open(c.dsn)
		if err == nil || sqlState(err) != "40001" || !time.Now().Before(deadline) {
			return conn, err
		}
		t := time.NewTimer(10 * time.Millisecond)
		select {
		case <-ctx.Done():
			t.Stop()
			return nil, ctx.Err()
		case <-t.C:
		}
	}
}

func (c *connector) Driver() driver.Driver { return drv }

// keeper holds a connection that keeps an in-memory database alive.
type keeper struct {
	mu   sync.Mutex
	conn driver.Conn
}

func (k *keeper) open(dsn string) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.conn != nil {
		return nil
	}
	c, err := drv.Open(dsn)
	if err != nil {
		return err
	}
	k.conn = c
	return nil
}

func (k *keeper) close() {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.conn != nil {
		_ = k.conn.Close()
		k.conn = nil
	}
}

// sqlState maps a SQLite result code to the SQLSTATE of its class.
func sqlState(err error) string {
	e, ok := errors.AsType[*sqlite.Error](err)
	if !ok {
		return ""
	}
	switch code := e.Code(); {
	case code == sqlite3.SQLITE_CONSTRAINT_UNIQUE, code == sqlite3.SQLITE_CONSTRAINT_PRIMARYKEY:
		return "23505"
	case code == sqlite3.SQLITE_CONSTRAINT_FOREIGNKEY,
		// How SQLite reports ON DELETE or UPDATE RESTRICT; RAISE in a
		// trigger of the app has the same code and its own message.
		code == sqlite3.SQLITE_CONSTRAINT_TRIGGER && strings.Contains(e.Error(), "FOREIGN KEY constraint failed"):
		return "23503"
	case code == sqlite3.SQLITE_CONSTRAINT_NOTNULL:
		return "23502"
	case code == sqlite3.SQLITE_CONSTRAINT_CHECK:
		return "23514"
	case code&0xff == sqlite3.SQLITE_BUSY, code == sqlite3.SQLITE_LOCKED_SHAREDCACHE:
		// The statement or BEGIN found the database locked by another
		// connection; inside a transaction the module rolls it back.
		return "40001"
	}
	return ""
}
