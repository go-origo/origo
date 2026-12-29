// Package database is the database driver of origo/session: sessions live in a table
// of the app's origo/database, so every instance of the app shares them and a restart
// keeps them:
//
//	import _ "github.com/go-origo/origo/session/database" // in bootstrap
//
// with SESSION_DRIVER=database. SESSION_URL names the table, sessions by default, or
// auth.sessions. A migration creates it:
//
//	schema.Create(ctx, "sessions", database.Table)
//
// It works on PostgreSQL and SQLite. Statements run outside the transaction of their
// ctx (db.Outside), so rolling back a db.Transaction never undoes a login. The
// store, Prune and DestroyByUser use the default connection, also on a ctx of
// db.Connection.
//
// It is a separate module, so that the session module does not depend on the database
// packages.
package database

import (
	"context"
	"errors"
	"strings"

	"github.com/go-origo/origo/core"
	db "github.com/go-origo/origo/database"
	"github.com/go-origo/origo/database/schema"
	"github.com/go-origo/origo/internal/dbmeta"
	"github.com/go-origo/origo/session"
)

// Driver stores origo/session in the table of the app's database that SESSION_URL
// names.
var Driver = session.RegisterDriver(session.Driver{
	Name:     "database",
	Validate: validate,
	Open: func(table, _ string) (session.Store, error) {
		if err := validate(table); err != nil {
			return nil, err
		}
		if table == "" {
			table = "sessions"
		}
		return store(table), nil
	},
})

func validate(table string) error {
	for part := range strings.SplitSeq(table, ".") {
		if table != "" && !dbmeta.ValidIdent(part) || strings.Count(table, ".") > 1 {
			return errors.New("it must name the sessions table, such as sessions or auth.sessions")
		}
	}
	return nil
}

// CreateTable creates the default sessions table in a migration.
// For a custom name use schema.Create(ctx, name, Table).
func CreateTable(ctx context.Context) error { return schema.Create(ctx, "sessions", Table) }

// DropTable drops the default sessions table in a migration.
func DropTable(ctx context.Context) error { return schema.Drop(ctx, "sessions") }

// Table defines the driver's table, for schema.Create in a migration. The columns
// besides payload serve the app's own queries, such as a list of a user's devices.
func Table(t *schema.Blueprint) {
	t.Text("id").Unique()
	t.Text("user_id")
	t.Text("ip_address")
	t.Text("user_agent")
	t.Binary("payload")
	t.Timestamp("created_at")
	t.Timestamp("last_activity")
	t.Timestamp("expires_at")
	t.Index("user_id")
	t.Index("expires_at")
}

// store is a session.Store on the table it names.
type store string

func (s store) row(id string) db.Builder { return db.Table(string(s)).Where(db.Eq("id", id)) }

func values(rec session.Record) db.Values {
	return db.Values{
		"user_id": rec.UserID, "ip_address": rec.IP, "user_agent": rec.UserAgent, "payload": rec.Payload,
		"created_at": rec.CreatedAt, "last_activity": rec.LastActivity, "expires_at": rec.ExpiresAt,
	}
}

// outside drops the transaction and the named connection of ctx.
func outside(ctx context.Context) context.Context { return db.Outside(db.Connection(ctx, "")) }

// Read implements session.Store.
func (s store) Read(ctx context.Context, id string) ([]byte, bool, error) {
	var row struct{ Payload []byte }
	err := s.row(id).Select("payload").First(outside(ctx), &row)
	if errors.Is(err, db.ErrNotFound) {
		return nil, false, nil
	}
	return row.Payload, err == nil, err
}

// Create implements session.Store.
func (s store) Create(ctx context.Context, id string, rec session.Record) error {
	v := values(rec)
	v["id"] = id
	return db.Table(string(s)).Insert(outside(ctx), v)
}

// Update implements session.Store.
func (s store) Update(ctx context.Context, id string, rec session.Record) (bool, error) {
	n, err := s.row(id).Update(outside(ctx), values(rec))
	return n > 0, err
}

// Delete implements session.Store.
func (s store) Delete(ctx context.Context, id string) (bool, error) {
	n, err := s.row(id).Delete(outside(ctx))
	return n > 0, err
}

// DestroyOthers implements session.UserSessions.
func (s store) DestroyOthers(ctx context.Context, userID, except string) error {
	_, err := db.Table(string(s)).Where(db.Eq("user_id", userID), db.Ne("id", except)).Delete(outside(ctx))
	return err
}

// Prune deletes the expired sessions of table and returns how many it deleted. Run it
// now and then, such as from a daily cron job: they only take space.
func Prune(ctx context.Context, table string) (int64, error) {
	return db.Table(table).Where(db.LTE("expires_at", core.Now(ctx))).Delete(outside(ctx))
}

// DestroyByUser ends every session in table of the user given to session.SetUser, as
// after a password change, and returns how many there were. The current session also ends.
// Their WebSocket connections close within a minute, or at once with ws.CloseConnections.
// Start a new login on a subsequent request, after the revocation.
func DestroyByUser(ctx context.Context, table, userID string) (int64, error) {
	if userID == "" {
		return 0, errors.New("database: DestroyByUser needs a user: \"\" would end every session without one")
	}
	return db.Table(table).Where(db.Eq("user_id", userID)).Delete(outside(ctx))
}
