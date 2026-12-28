// Package inbox is the channel of origo/notification that stores notifications in a table of
// the app's database, for users to read in the app. Add it in bootstrap, and create its table
// in a migration:
//
//	origo.Section[notification.Config](cfg).Channels = []notification.Channel{inbox.Channel}
//
//	migrate.Migration{Name: "2026_01_02_150405_create_notifications_table", Run: inbox.CreateTable}
//
// A user is reached by the key of notification.Notifiable. For(user) lists, counts, marks and
// deletes what one user has, and Prune the old ones of all:
//
//	page, err := inbox.For(&in.User).Unread().List(ctx, db.Cursor(in.Cursor, 20))
//
// All of it runs on the default connection of origo/database, PostgreSQL or SQLite, and joins
// the transaction of ctx.
package inbox

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"reflect"
	"time"

	"github.com/go-origo/origo/core"
	db "github.com/go-origo/origo/database"
	"github.com/go-origo/origo/database/model"
	"github.com/go-origo/origo/database/schema"
	"github.com/go-origo/origo/internal/channel"
	"github.com/go-origo/origo/notification"
	"github.com/go-origo/origo/notification/internal/key"
	"github.com/go-origo/origo/notification/internal/seam"
)

// Message is what a notification stores for its user.
type Message struct {
	// Type tells the app what happened, such as "invoice.paid".
	Type string `json:"type"`
	// Data is what the app shows. It must encode as JSON.
	Data any `json:"data"`
}

// Channel stores each Message, under the name "inbox".
var Channel = notification.NewChannel("inbox",
	func(u notification.Notifiable) key.Key { return key.Key(u.NotificationKey()) }, store)

// Validate checks the message, and that the app has a database. Send calls it before
// anything is sent or queued.
func (m Message) Validate(ctx context.Context) error {
	if m.Type == "" {
		return errors.New("the Type of the inbox message is empty")
	}
	if _, err := channel.MarshalJSON(m.Data); err != nil {
		return fmt.Errorf("encode the Data: %w", err)
	}
	st, err := seam.From(ctx)
	if err != nil || st.Faked {
		return err
	}
	_, err = db.DialectOf(storage(ctx))
	return err
}

// UnmarshalJSON keeps Data as it was encoded, with its large numbers.
func (m *Message) UnmarshalJSON(data []byte) error {
	var s struct {
		Type string         `json:"type"`
		Data jsontext.Value `json:"data"`
	}
	if err := channel.UnmarshalJSON(data, &s); err != nil {
		return err
	}
	m.Type, m.Data = s.Type, s.Data
	return nil
}

// Record is a stored notification: a model of origo/database, for the app's own queries.
type Record struct {
	ID             string         `json:"id"`
	NotifiableType string         `json:"-"`
	NotifiableID   string         `json:"-"`
	Type           string         `json:"type"`
	Data           jsontext.Value `json:"data" db:",json"`
	ReadAt         *time.Time     `json:"read_at"`
	CreatedAt      time.Time      `json:"created_at"`
}

// TableName returns "notifications".
func (Record) TableName() string { return table }

const table = "notifications"

// Table defines the notifications table, for schema.Create in a migration that adds columns
// to it. A NOT NULL one needs a default.
func Table(t *schema.Blueprint) {
	t.Text("id").Unique()
	t.Text("notifiable_type")
	t.Text("notifiable_id")
	t.Text("type")
	t.JSON("data")
	t.Timestamp("read_at").Nullable()
	t.Timestamp("created_at")
	t.Index("notifiable_type", "notifiable_id", "created_at")
	t.Index("created_at")
}

// CreateTable creates the notifications table in a migration.
func CreateTable(ctx context.Context) error { return schema.Create(ctx, table, Table) }

// DropTable drops the notifications table in a migration.
func DropTable(ctx context.Context) error { return schema.Drop(ctx, table) }

// storage selects the default connection, and keeps its transaction.
func storage(ctx context.Context) context.Context { return db.Connection(ctx, "") }

func store(ctx context.Context, to key.Key, m Message) error {
	kind, id, err := to.Split()
	if err != nil {
		return err
	}
	data, err := channel.MarshalJSON(m.Data)
	if err != nil {
		return err
	}
	d := notification.DeliveryOf(ctx)
	// A job that runs again finds its row: writing the type it has leaves read_at alone.
	return model.Upsert(storage(ctx), &Record{
		ID: d.ID, NotifiableType: kind, NotifiableID: id, Type: m.Type, Data: data, CreatedAt: d.CreatedAt,
	}, db.Conflict("id"), db.UpdateColumns("type"))
}

// NotFound is returned when a user has no notification with an ID.
type NotFound struct {
	core.NotFound[NotFound] `message:"notification not found"`
}

// Inbox is the notifications of one user. No method reaches those of another, so IDs can
// come from a client.
type Inbox struct {
	kind, id string
	err      error
	unread   bool
}

// For returns the notifications of user. Its methods fail when user has no key.
func For(user notification.Notifiable) Inbox {
	if v := reflect.ValueOf(user); !v.IsValid() || v.Kind() == reflect.Pointer && v.IsNil() {
		return Inbox{err: errors.New("notification: the user of the inbox is nil")}
	}
	in := Inbox{}
	if in.kind, in.id, in.err = key.Key(user.NotificationKey()).Split(); in.err != nil {
		in.err = fmt.Errorf("notification: %w", in.err)
	}
	return in
}

// Unread keeps only the notifications not marked as read.
func (in Inbox) Unread() Inbox {
	in.unread = true
	return in
}

// Query returns a query on the notifications, for what the methods below don't do.
func (in Inbox) Query() (model.Builder[Record], error) {
	q := model.Query[Record]().Where(db.Eq("notifiable_type", in.kind), db.Eq("notifiable_id", in.id))
	if in.unread {
		q = q.Where(db.IsNull("read_at"))
	}
	return q, in.err
}

// List returns a page of the notifications, newest first.
func (in Inbox) List(ctx context.Context, page db.CursorRequest) (db.CursorPaginator[Record], error) {
	q, err := in.Query()
	if err != nil {
		return db.CursorPaginator[Record]{}, err
	}
	return q.OrderByDesc("created_at").OrderByDesc("id").CursorPaginate(storage(ctx), page)
}

// Find returns the notification with this ID, or NotFound.
func (in Inbox) Find(ctx context.Context, id string) (Record, error) {
	q, err := in.Query()
	if err != nil {
		return Record{}, err
	}
	r, err := q.Where(db.Eq("id", id)).First(storage(ctx))
	if errors.Is(err, db.ErrNotFound) {
		return Record{}, NotFound{}
	}
	return r, err
}

// Count returns how many notifications there are.
func (in Inbox) Count(ctx context.Context) (int64, error) {
	q, err := in.Query()
	if err != nil {
		return 0, err
	}
	return q.Count(storage(ctx))
}

// UnreadCount returns how many notifications are not marked as read.
func (in Inbox) UnreadCount(ctx context.Context) (int64, error) { return in.Unread().Count(ctx) }

// MarkAsRead marks the notification with this ID as read, now unless it already is. It
// returns NotFound when there is none.
func (in Inbox) MarkAsRead(ctx context.Context, id string) error {
	unread, err := in.Unread().Query()
	if err != nil {
		return err
	}
	n, err := unread.Where(db.Eq("id", id)).Update(storage(ctx), db.Values{"read_at": core.Now(ctx).UTC()})
	if err != nil || n > 0 {
		return err
	}
	in.unread = false
	_, err = in.Find(ctx, id)
	return err
}

// MarkAllAsRead marks every notification as read and returns how many were not.
func (in Inbox) MarkAllAsRead(ctx context.Context) (int64, error) {
	q, err := in.Unread().Query()
	if err != nil {
		return 0, err
	}
	return q.Update(storage(ctx), db.Values{"read_at": core.Now(ctx).UTC()})
}

// Delete deletes the notification with this ID, or returns NotFound.
func (in Inbox) Delete(ctx context.Context, id string) error {
	q, err := in.Query()
	if err != nil {
		return err
	}
	n, err := q.Where(db.Eq("id", id)).Delete(storage(ctx))
	if err == nil && n == 0 {
		return NotFound{}
	}
	return err
}

// Prune deletes the notifications of every user, read or not, that are older than age, and
// returns how many. Run it now and then, such as from a daily cron job.
func Prune(ctx context.Context, age time.Duration) (int64, error) {
	if age <= 0 {
		return 0, errors.New("notification: Prune needs a positive age")
	}
	return model.Query[Record]().Where(db.LT("created_at", core.Now(ctx).Add(-age).UTC())).Delete(storage(ctx))
}
