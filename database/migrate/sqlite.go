package migrate

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/go-origo/origo/database/internal/plan"
)

// sqliteLocker is the migration lock on SQLite, which has no session
// locks. A dedicated connection attaches a lock file next to the database
// and holds a write transaction on it, never on the database: migrations
// run meanwhile, and a runner that dies releases the file lock with its
// process. An in-memory database, private to one connection of an app, has a
// lock of that connection.
type sqliteLocker struct {
	app     context.Context // of the app, for its pool
	timeout time.Duration
	pool    *sql.DB
	conn    *sql.Conn
	memory  chan struct{} // held
}

var errLocked = fmt.Errorf("%w: another runner holds the migration lock", ErrRefused)

func (l *sqliteLocker) Lock(ctx context.Context, pool *sql.DB) error {
	var file string
	if err := pool.QueryRowContext(ctx, "SELECT file FROM pragma_database_list WHERE name = 'main'").Scan(&file); err != nil {
		return plan.Wrap(nil, "cannot read the database file", "", err)
	}
	ctx, cancel := context.WithTimeout(ctx, l.timeout)
	defer cancel()
	if file == "" {
		held, err := plan.MemoryLock(l.app) //nolint:contextcheck // only looks up the lock of the app's connection
		if err != nil {
			return err
		}
		select {
		case held <- struct{}{}:
			l.memory = held
			return nil
		case <-ctx.Done():
			return errLocked
		}
	}
	lp, err := plan.OpenPool(l.app, 1) //nolint:contextcheck // the lock pool lives in the app context, beyond this call
	if err != nil {
		return err
	}
	conn, err := lp.Conn(ctx)
	if err == nil {
		err = hold(ctx, conn, file+"-migrate.lock")
		if err != nil {
			_ = conn.Close()
		}
	}
	if err != nil {
		_ = lp.Close()
		if ctx.Err() != nil {
			return errLocked
		}
		return err
	}
	l.pool, l.conn = lp, conn
	return nil
}

// hold attaches the lock file to conn and takes its write lock, retrying
// until ctx ends.
func hold(ctx context.Context, conn *sql.Conn, path string) error {
	// Private, as the driver creates the database: SQLite would make it 0644.
	// Any error is left to SQLite's own open.
	if f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600); err == nil { //nolint:gosec // G304: path is next to the database file DATABASE_URL names
		_ = f.Close()
	}
	if _, err := conn.ExecContext(ctx, "ATTACH DATABASE $1 AS origo_migrate_lock", path); err != nil {
		return plan.Wrap(nil, "cannot open the migration lock file", "", err)
	}
	if _, err := conn.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS origo_migrate_lock."held" ("at" integer)`); err != nil && ctx.Err() == nil {
		return plan.Wrap(nil, "cannot create the migration lock", "", err)
	}
	for {
		// A plain BEGIN takes no lock: the INSERT then locks the lock
		// file only, not the database the migrations write.
		_, err := conn.ExecContext(ctx, "BEGIN")
		if err == nil {
			_, err = conn.ExecContext(ctx, `INSERT INTO origo_migrate_lock."held" ("at") VALUES ($1)`, time.Now().Unix())
			if err == nil {
				return nil
			}
			_, _ = conn.ExecContext(context.WithoutCancel(ctx), "ROLLBACK")
		}
		if ctx.Err() == nil && !busy(err) {
			return plan.Wrap(nil, "cannot lock the migration lock file; check that this user can write it", "", err)
		}
		t := time.NewTimer(50 * time.Millisecond)
		select {
		case <-ctx.Done():
			t.Stop()
			return ctx.Err()
		case <-t.C:
		}
	}
}

// busy reports whether err is SQLITE_BUSY, that is another runner holds the
// lock, from the result code of the driver, which this module does not import.
func busy(err error) bool {
	const sqliteBusy = 5
	e, ok := errors.AsType[interface {
		error
		Code() int
	}](err)
	return ok && e.Code()&0xff == sqliteBusy
}

func (l *sqliteLocker) Unlock(ctx context.Context, _ *sql.DB) error {
	if l.memory != nil {
		<-l.memory
		l.memory = nil
		return nil
	}
	if l.conn == nil {
		return nil
	}
	ctx = context.WithoutCancel(ctx)
	_, err := l.conn.ExecContext(ctx, "ROLLBACK")
	err = errors.Join(err, l.conn.Close(), l.pool.Close())
	l.conn, l.pool = nil, nil
	if err != nil {
		return plan.Wrap(nil, "cannot release the migration lock", "", err)
	}
	return nil
}

// dropSQLite drops every table and view of the database, for Fresh, with
// foreign keys off on its own connection so the order does not matter, in one
// transaction: a failure keeps them all.
func dropSQLite(ctx context.Context) error {
	pool, err := plan.OpenPool(ctx, 1)
	if err != nil {
		return err
	}
	defer pool.Close()
	conn, err := pool.Conn(ctx)
	if err != nil {
		return plan.Wrap(nil, "cannot connect", "", err)
	}
	defer conn.Close()
	var objects []struct{ kind, name string }
	rows, err := conn.QueryContext(ctx, `SELECT type, name FROM sqlite_schema WHERE type IN ('table', 'view') AND name NOT LIKE 'sqlite!_%' ESCAPE '!' ORDER BY type DESC`)
	if err != nil {
		return plan.Wrap(nil, "cannot list the tables", "", err)
	}
	for rows.Next() {
		var o struct{ kind, name string }
		if err := rows.Scan(&o.kind, &o.name); err != nil {
			_ = rows.Close()
			return plan.Wrap(nil, "cannot list the tables", "", err)
		}
		objects = append(objects, o)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return plan.Wrap(nil, "cannot list the tables", "", err)
	}
	// The connection, its foreign_keys setting and a transaction left open
	// by a failure end with the pool.
	// The PRAGMA has no effect inside a transaction.
	stmts := []string{"PRAGMA foreign_keys = OFF", "BEGIN IMMEDIATE"}
	// Views first (type DESC), then tables; names come from the catalog
	// and are quoted whatever they hold. Dropping a table also drops its
	// AUTOINCREMENT counter.
	for _, o := range objects {
		stmts = append(stmts, "DROP "+strings.ToUpper(o.kind)+` IF EXISTS "`+strings.ReplaceAll(o.name, `"`, `""`)+`"`)
	}
	stmts = append(stmts, "COMMIT")
	for _, s := range stmts {
		if _, err := conn.ExecContext(ctx, s); err != nil {
			return plan.Wrap(nil, "cannot drop the tables", "", err)
		}
	}
	return nil
}
