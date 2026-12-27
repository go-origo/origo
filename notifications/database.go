package notifications

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"time"

	"github.com/go-origo/origo/core"
	db "github.com/go-origo/origo/database"
	"github.com/go-origo/origo/database/model"
	"github.com/go-origo/origo/database/schema"
)

// DatabaseNotification is a Notification that ChannelDatabase stores.
type DatabaseNotification interface {
	Notification
	// ToDatabase returns the Data of the Record, which must encode as JSON.
	ToDatabase(ctx context.Context, notifiable any) (any, error)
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

// NotificationsTable defines the table of the database channel, for schema.Create in a
// migration that adds columns to it. A NOT NULL one needs a default.
func NotificationsTable(t *schema.Blueprint) {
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

// CreateNotificationsTable creates the notifications table in a migration.
func CreateNotificationsTable(ctx context.Context) error {
	return schema.Create(ctx, table, NotificationsTable)
}

// DropNotificationsTable drops the notifications table in a migration.
func DropNotificationsTable(ctx context.Context) error { return schema.Drop(ctx, table) }

// storage selects the default connection, and keeps its transaction.
func storage(ctx context.Context) context.Context { return db.Connection(ctx, "") }

type stored struct {
	Key       string         `json:"key"`
	Data      jsontext.Value `json:"data"`
	CreatedAt time.Time      `json:"created_at"`
}

func prepareDatabase(ctx context.Context, st *state, _ Delivery, to any, n Notification) (stored, error) {
	s, ok := n.(DatabaseNotification)
	if !ok {
		return stored{}, unsupported(n, "ToDatabase")
	}
	key, err := keyRoute(ChannelDatabase, to)
	if err != nil {
		return stored{}, err
	}
	if st.cfg.fake == nil {
		// An app without a database fails before the other channels send anything.
		if _, err := db.DialectOf(storage(ctx)); err != nil {
			return stored{}, err
		}
	}
	data, err := toJSON(s.ToDatabase(ctx, to))
	return stored{key, data, core.Now(ctx).UTC()}, err
}

func deliverDatabase(ctx context.Context, _ *state, d Delivery, s stored) error {
	kind, id, err := splitKey(s.Key)
	if err != nil {
		return invalid(err.Error())
	}
	// A job that runs again finds its row: writing the type it has leaves read_at alone.
	return model.Upsert(storage(ctx), &Record{
		ID: d.ID, NotifiableType: kind, NotifiableID: id, Type: d.Type, Data: s.Data, CreatedAt: s.CreatedAt.UTC(),
	}, db.Conflict("id"), db.UpdateColumns("type"))
}

// Inbox is the stored notifications of one recipient. No method reaches those of another,
// so IDs can come from a client.
type Inbox struct {
	kind, id string
	err      error
	unread   bool
}

// For returns the notifications of notifiable. Its methods fail when notifiable has no
// key.
func For(notifiable any) Inbox {
	if isNil(notifiable) {
		return Inbox{err: &Error{Kind: ErrInvalid, Channel: ChannelDatabase, Detail: "the recipient is nil"}}
	}
	key, err := keyRoute(ChannelDatabase, notifiable)
	if err != nil {
		return Inbox{err: describeError(Delivery{Channel: ChannelDatabase, Recipient: keyOf(notifiable)}, err, nil)}
	}
	in := Inbox{}
	in.kind, in.id, in.err = splitKey(key)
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

// List returns a page of the notifications, newest first:
//
//	page, err := notifications.For(user).Unread().List(ctx, db.Cursor(in.Cursor, 20))
func (in Inbox) List(ctx context.Context, page db.CursorRequest) (db.CursorPaginator[Record], error) {
	q, err := in.Query()
	if err != nil {
		return db.CursorPaginator[Record]{}, err
	}
	return q.OrderByDesc("created_at").OrderByDesc("id").CursorPaginate(storage(ctx), page)
}

// Find returns the notification with this ID, or NotificationNotFound.
func (in Inbox) Find(ctx context.Context, id string) (Record, error) {
	q, err := in.Query()
	if err != nil {
		return Record{}, err
	}
	r, err := q.Where(db.Eq("id", id)).First(storage(ctx))
	if errors.Is(err, db.ErrNotFound) {
		return Record{}, NotificationNotFound{}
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
// returns NotificationNotFound when there is none.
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

// Delete deletes the notification with this ID, or returns NotificationNotFound.
func (in Inbox) Delete(ctx context.Context, id string) error {
	q, err := in.Query()
	if err != nil {
		return err
	}
	n, err := q.Where(db.Eq("id", id)).Delete(storage(ctx))
	if err == nil && n == 0 {
		return NotificationNotFound{}
	}
	return err
}

// Prune deletes the notifications of every recipient, read or not, that are older than
// age, and returns how many. Run it now and then, such as from a daily cron job.
func Prune(ctx context.Context, age time.Duration) (int64, error) {
	if age <= 0 {
		return 0, errors.New("notifications: Prune needs a positive age")
	}
	return model.Query[Record]().Where(db.LT("created_at", core.Now(ctx).Add(-age).UTC())).Delete(storage(ctx))
}
