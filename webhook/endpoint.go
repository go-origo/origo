package webhook

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"uuid"

	"github.com/go-origo/origo/core"
	db "github.com/go-origo/origo/database"
	"github.com/go-origo/origo/database/schema"
	"github.com/go-origo/origo/hash"
	"github.com/go-origo/origo/internal/channel"
	"github.com/go-origo/origo/internal/commit"
)

const (
	endpoints  = "webhook_endpoints"
	messages   = "webhook_messages"
	deliveries = "webhook_deliveries"

	maxOwner  = 255
	maxEvents = 100
	// rotation is how long the replaced secret of an endpoint still signs.
	rotation = 24 * time.Hour
	// slotTries ends the search for a free slot in a transaction that can't see who took it,
	// one with an isolation above READ COMMITTED.
	slotTries = 100
)

// CreateTables creates the tables of the package in a migration: webhook_endpoints,
// webhook_messages and webhook_deliveries.
func CreateTables(ctx context.Context) error {
	return errors.Join(
		schema.Create(ctx, endpoints, func(t *schema.Blueprint) {
			t.Text("id").Unique()
			t.String("owner", maxOwner)
			// The first free number from 0, so that requests at the same time can't create more
			// endpoints than Config.MaxEndpoints.
			t.Integer("slot")
			t.Text("url")
			t.JSON("events")
			t.Binary("secret")
			t.Binary("previous_secret").Nullable()
			t.Timestamp("previous_until").Nullable()
			t.Timestamp("failing_since").Nullable()
			t.Timestamp("disabled_at").Nullable()
			t.Timestamp("created_at")
			t.UniqueIndex("owner", "slot")
		}),
		schema.Create(ctx, messages, func(t *schema.Blueprint) {
			t.Text("id").Unique()
			t.Text("type")
			// Not JSON, which would change the bytes that are signed.
			t.Binary("payload")
			t.Timestamp("created_at")
			t.Index("created_at")
		}),
		schema.Create(ctx, deliveries, func(t *schema.Blueprint) {
			t.Text("id").Unique()
			t.Text("message_id").References(messages, "id").CascadeOnDelete()
			// Without a foreign key, whose lock would make a transaction that sends an event
			// wait for one that deletes the endpoint, and fail, and hold up the results of the
			// other deliveries to it.
			t.Text("endpoint_id")
			t.Text("status")
			t.Integer("attempts").Default(0)
			t.Integer("response_status").Nullable()
			t.Text("response").Default("")
			t.Text("error").Default("")
			t.BigInteger("duration").Default(0)
			t.Timestamp("attempted_at").Nullable()
			t.Timestamp("next_attempt_at").Nullable()
			t.Timestamp("created_at")
			t.Index("message_id")
			t.Index("endpoint_id", "id")
		}),
	)
}

// NewEndpoint is what a customer says of an endpoint. Embed it in the input of a command.
type NewEndpoint struct {
	// URL gets a POST request for each event.
	URL string `json:"url" validate:"required"`
	// Events are the names of the events to send there, at least one. A name that the app
	// never sends is accepted: check them in the command.
	Events []string `json:"events" validate:"required"`
}

// Endpoint is a URL of a customer that gets events.
type Endpoint struct {
	ID     string   `json:"id"`
	URL    string   `json:"url"`
	Events []string `json:"events" db:",json"`
	// DisabledAt is when the endpoint stopped getting events, nil while it does.
	DisabledAt *time.Time `json:"disabled_at"`
	CreatedAt  time.Time  `json:"created_at"`
}

var endpointColumns = []string{"id", "url", "events", "disabled_at", "created_at"}

// Disabled says which endpoint gets no more events, and why.
type Disabled struct {
	Owner    string   `json:"owner"`
	Endpoint Endpoint `json:"endpoint"`
	Reason   string   `json:"reason"`
}

// EndpointDisabled is the event for an endpoint that this package disabled, because it
// answered 410 Gone or kept failing. Tell its owner in a listener, since the customer may
// not know that something is wrong.
var EndpointDisabled = core.Event[Disabled]("webhook.endpoint_disabled")

// from returns the state, and ctx on the default connection, which has the tables.
func from(ctx context.Context, owner string) (*state, context.Context, error) {
	st, err := module.From(ctx)
	if err != nil {
		return nil, nil, err
	}
	if owner == "" || len(owner) > maxOwner {
		return nil, nil, fmt.Errorf("webhook: the owner must have between 1 and %d bytes", maxOwner)
	}
	return st, db.Connection(ctx, ""), nil
}

// now is the time of the app with the precision of the database.
func now(ctx context.Context) time.Time { return core.Now(ctx).UTC().Truncate(time.Microsecond) }

func newID(prefix string) string {
	return prefix + strings.ReplaceAll(uuid.NewV7().String(), "-", "")
}

// owned selects an endpoint of owner.
func owned(owner, id string) db.Builder {
	return db.Table(endpoints).Where(db.Eq("id", id), db.Eq("owner", owner))
}

func find(ctx context.Context, owner, id string) (Endpoint, error) {
	var e Endpoint
	err := owned(owner, id).Select(endpointColumns...).First(ctx, &e)
	if errors.Is(err, db.ErrNotFound) {
		return e, NotFound{}
	}
	return e, err
}

// check returns the events of n as the database stores them.
func (st *state) check(ctx context.Context, n NewEndpoint) (string, error) {
	if len(n.Events) == 0 || len(n.Events) > maxEvents {
		return "", Refused{Reason: fmt.Sprintf("name between 1 and %d events", maxEvents)}
	}
	for _, e := range n.Events {
		if !validEvent(e) {
			return "", Refused{Reason: "an event has a name such as order.paid"}
		}
	}
	if err := st.client.Check(ctx, n.URL); err != nil {
		return "", Refused{Reason: "the URL can't be used: " + err.Error()}
	}
	events, err := channel.MarshalJSON(n.Events)
	return string(events), err
}

// validEvent accepts the names that the specification recommends: letters, digits and _, in
// parts with a full stop between them.
func validEvent(name string) bool {
	if len(name) > 128 {
		return false
	}
	for part := range strings.SplitSeq(name, ".") {
		if part == "" || strings.ContainsFunc(part, func(r rune) bool {
			return r != '_' && (r < '0' || r > '9') && (r < 'A' || r > 'Z') && (r < 'a' || r > 'z')
		}) {
			return false
		}
	}
	return true
}

// CreateEndpoint adds an endpoint of owner and returns it with its secret, which the
// customer needs to verify the messages and which no function returns again. It fails with
// Refused for a URL that is not https on a public address, without a valid event, or when
// the owner already has Config.MaxEndpoints, the disabled ones included.
func CreateEndpoint(ctx context.Context, owner string, n NewEndpoint) (Endpoint, string, error) {
	st, ctx, err := from(ctx, owner)
	if err != nil {
		return Endpoint{}, "", err
	}
	events, err := st.check(ctx, n)
	if err != nil {
		return Endpoint{}, "", err
	}
	secret := newSecret()
	sealed, err := hash.Encrypt(ctx, []byte(secret))
	if err != nil {
		return Endpoint{}, "", err
	}
	e := Endpoint{ID: newID("ep_"), URL: n.URL, Events: slices.Clone(n.Events), CreatedAt: now(ctx)}
	err = st.insert(ctx, owner, db.Values{
		"id": e.ID, "owner": owner, "url": e.URL, "events": events, "secret": sealed, "created_at": e.CreatedAt,
	})
	if err != nil {
		return Endpoint{}, "", err
	}
	return e, secret, nil
}

// insert stores an endpoint in the first free slot of owner. When another request takes that
// slot at the same moment, it tries the next one.
func (st *state) insert(ctx context.Context, owner string, values db.Values) error {
	for try := 1; ; try++ {
		var used []struct{ Slot int }
		err := db.Table(endpoints).Where(db.Eq("owner", owner)).Select("slot").OrderBy("slot").Get(ctx, &used)
		if err != nil {
			return err
		}
		if len(used) >= st.cfg.MaxEndpoints {
			return Refused{Reason: fmt.Sprintf("the maximum number of endpoints is %d: delete one first", st.cfg.MaxEndpoints)}
		}
		slot := 0
		for slot < len(used) && used[slot].Slot == slot {
			slot++
		}
		values["slot"] = slot
		// A savepoint, so that a conflict doesn't end the transaction of the caller.
		err = db.Transaction(ctx, func(ctx context.Context) error { return db.Table(endpoints).Insert(ctx, values) })
		if !errors.Is(err, db.ErrConflict) || try >= slotTries {
			return err
		}
	}
}

// Endpoints returns the endpoints of owner, the oldest first.
func Endpoints(ctx context.Context, owner string) ([]Endpoint, error) {
	_, ctx, err := from(ctx, owner)
	if err != nil {
		return nil, err
	}
	out := []Endpoint{}
	err = db.Table(endpoints).Where(db.Eq("owner", owner)).Select(endpointColumns...).OrderBy("id").Get(ctx, &out)
	return out, err
}

// UpdateEndpoint replaces the URL and the events of an endpoint and, if it was disabled,
// enables it again. It keeps the secret, and the deliveries that still wait go to the new
// URL. It fails with NotFound, or with Refused for a URL or events that CreateEndpoint
// refuses.
func UpdateEndpoint(ctx context.Context, owner, id string, n NewEndpoint) (Endpoint, error) {
	st, ctx, err := from(ctx, owner)
	if err != nil {
		return Endpoint{}, err
	}
	e, err := find(ctx, owner, id)
	if err != nil {
		return Endpoint{}, err
	}
	events, err := st.check(ctx, n)
	if err != nil {
		return Endpoint{}, err
	}
	changed, err := owned(owner, id).Update(ctx, db.Values{
		"url": n.URL, "events": events, "disabled_at": nil, "failing_since": nil,
	})
	if err == nil && changed == 0 {
		err = NotFound{}
	}
	if err != nil {
		return Endpoint{}, err
	}
	e.URL, e.Events, e.DisabledAt = n.URL, slices.Clone(n.Events), nil
	return e, nil
}

// DeleteEndpoint deletes an endpoint with its deliveries, those that wait included. It fails
// with NotFound.
func DeleteEndpoint(ctx context.Context, owner, id string) error {
	_, ctx, err := from(ctx, owner)
	if err != nil {
		return err
	}
	return db.Transaction(ctx, func(ctx context.Context) error {
		n, err := owned(owner, id).Delete(ctx)
		if err == nil && n == 0 {
			err = NotFound{}
		}
		if err != nil {
			return err
		}
		// One that Send stores at this moment stays until Prune, and its job does nothing.
		_, err = db.Table(deliveries).Where(db.Eq("endpoint_id", id)).Delete(ctx)
		return err
	})
}

// RotateSecret gives an endpoint a new secret and returns it, this once. For 24 hours each
// message has two signatures, with the new and with the replaced secret, so that the
// customer can change it without losing any. A second rotation in that time ends the first
// secret at once. It fails with NotFound.
func RotateSecret(ctx context.Context, owner, id string) (string, error) {
	_, ctx, err := from(ctx, owner)
	if err != nil {
		return "", err
	}
	secret := newSecret()
	sealed, err := hash.Encrypt(ctx, []byte(secret))
	if err != nil {
		return "", err
	}
	err = db.Transaction(ctx, func(ctx context.Context) error {
		var old struct{ Secret []byte }
		err := owned(owner, id).Select("secret").ForUpdate().First(ctx, &old)
		if errors.Is(err, db.ErrNotFound) {
			return NotFound{}
		}
		if err == nil {
			_, err = owned(owner, id).Update(ctx, db.Values{
				"secret": sealed, "previous_secret": old.Secret, "previous_until": now(ctx).Add(rotation),
			})
		}
		return err
	})
	if err != nil {
		return "", err
	}
	return secret, nil
}

// joins refuses a transaction of another connection than the default one, whose rollback
// would not undo what this package stores.
func joins(ctx context.Context) error {
	c, err := commit.AcquireSQL(ctx)
	if err != nil {
		return err
	}
	defer c.Release()
	if c.Foreign {
		return errors.New("webhook: the transaction is on another connection than the default one, so its rollback would not stop the delivery: use db.Outside to send anyway")
	}
	return nil
}
