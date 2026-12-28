package billing

import (
	"context"
	"errors"
	"time"

	"github.com/go-origo/origo/core"
	db "github.com/go-origo/origo/database"
	"github.com/go-origo/origo/database/schema"
	"github.com/go-origo/origo/internal/channel"
)

// CreateTables creates billing_customers, billing_subscriptions and billing_events, as a
// migration.
func CreateTables(ctx context.Context) error {
	if err := schema.Create(ctx, "billing_customers", func(t *schema.Blueprint) {
		t.ID()
		t.String("provider")
		t.Text("customer_id") // Customer.ID
		t.Text("provider_id")
		t.BigInteger("sync_count").Default(0)
		t.BigInteger("synced").Default(0) // the sync_count of the subscriptions stored
		t.Timestamps()
		t.UniqueIndex("provider", "customer_id")
		t.UniqueIndex("provider", "provider_id")
	}); err != nil {
		return err
	}
	if err := schema.Create(ctx, "billing_subscriptions", func(t *schema.Blueprint) {
		t.ID()
		t.ForeignID("billing_customer_id").Constrained().CascadeOnDelete()
		t.Text("provider_id")
		t.String("status")
		t.JSON("prices")
		t.Timestamp("trial_ends_at").Nullable()
		t.Timestamp("ends_at").Nullable()
		t.Timestamp("created_at")
		t.UniqueIndex("billing_customer_id", "provider_id")
	}); err != nil {
		return err
	}
	return schema.Create(ctx, "billing_events", func(t *schema.Blueprint) {
		t.ID()
		t.String("provider")
		t.Text("event_id")
		t.Text("type")
		t.Timestamp("created_at")
		t.UniqueIndex("provider", "event_id")
		t.Index("created_at")
	})
}

// customer is a row of billing_customers.
type customer struct {
	ID         int64
	CustomerID string
	ProviderID string
}

// findCustomer returns the customer whose column is id, or nil.
func (st *state) findCustomer(ctx context.Context, column, id string) (*customer, error) {
	var c customer
	err := db.Table("billing_customers").Select("id", "customer_id", "provider_id").
		Where(db.Eq("provider", st.cfg.Driver), db.Eq(column, id)).First(ctx, &c)
	if errors.Is(err, db.ErrNotFound) {
		return nil, nil
	}
	return &c, err
}

// addCustomer stores c unless another call did it first, and returns the one stored.
func (st *state) addCustomer(ctx context.Context, c Customer, providerID string) (*customer, error) {
	if _, err := db.Exec(ctx, `INSERT INTO billing_customers (provider, customer_id, provider_id)
		VALUES ($1, $2, $3) ON CONFLICT DO NOTHING`, st.cfg.Driver, c.ID, providerID); err != nil {
		return nil, err
	}
	row, err := st.findCustomer(ctx, "customer_id", c.ID)
	if err == nil && row == nil {
		err = errors.New("billing: the provider returned the customer of another account")
	}
	return row, err
}

type subscriptionRow struct {
	ProviderID  string
	Status      string
	Prices      []string `db:"prices,json"`
	TrialEndsAt *time.Time
	EndsAt      *time.Time
	CreatedAt   time.Time
}

// stored returns the subscriptions the app has of the customer whose column is id, newest
// first, with the prices of the provider.
func (st *state) stored(ctx context.Context, column, id string) ([]Subscription, error) {
	var rows []subscriptionRow
	const s, c = "billing_subscriptions.", "billing_customers."
	if err := db.Table("billing_subscriptions").
		Join("billing_customers", c+"id", s+"billing_customer_id").
		Select(s+"provider_id", s+"status", s+"prices", s+"trial_ends_at", s+"ends_at", s+"created_at").
		Where(db.Eq(c+"provider", st.cfg.Driver), db.Eq(c+column, id)).
		OrderByDesc(s+"created_at").OrderByDesc(s+"id").Get(ctx, &rows); err != nil {
		return nil, err
	}
	subs := make([]Subscription, len(rows))
	for i, r := range rows {
		subs[i] = Subscription{
			ID: r.ProviderID, Status: Status(r.Status), Prices: r.Prices,
			TrialEndsAt: utc(r.TrialEndsAt), EndsAt: utc(r.EndsAt), CreatedAt: r.CreatedAt.UTC(),
		}
	}
	return subs, nil
}

// appCopy is what the app has of a customer, for the fake.
type appCopy struct {
	SyncCount int64          // the version of the last read that began
	Synced    int64          // the version of subs
	Subs      []Subscription `db:"-"`
}

// copyOf returns the copy of a customer of the provider, empty for one the app does not know.
func (st *state) copyOf(ctx context.Context, providerID string) (a appCopy, err error) {
	err = db.Table("billing_customers").Select("sync_count", "synced").
		Where(db.Eq("provider", st.cfg.Driver), db.Eq("provider_id", providerID)).First(ctx, &a)
	if errors.Is(err, db.ErrNotFound) {
		return a, nil
	}
	if err == nil {
		a.Subs, err = st.stored(ctx, "provider_id", providerID)
	}
	return a, err
}

func utc(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	return new(t.UTC())
}

// providerTimeout bounds a read of the subscriptions, since a provider waits only a few
// seconds for the answer to its webhook.
const providerTimeout = 3 * time.Second

// fetch reads the subscriptions of c at the provider. version orders the reads: whatever a
// webhook or a change announced happened before the version of its own read was taken, so
// the read with the highest version knows it.
func (st *state) fetch(ctx context.Context, c *customer) (version int64, subs []Subscription, err error) {
	var row struct{ SyncCount int64 }
	if err := db.SelectOne(ctx, &row, `UPDATE billing_customers SET sync_count = sync_count + 1
		WHERE id = $1 RETURNING sync_count`, c.ID); err != nil {
		return 0, nil, err
	}
	subs, err = st.current(ctx, c)
	return row.SyncCount, subs, err
}

// current returns the subscriptions of c at the provider.
func (st *state) current(ctx context.Context, c *customer) ([]Subscription, error) {
	limited, cancel := context.WithTimeout(ctx, providerTimeout)
	defer cancel()
	subs, err := st.provider.Subscriptions(limited, c.ProviderID)
	if err != nil && limited.Err() != nil && ctx.Err() == nil {
		return nil, ErrUnavailable
	}
	return subs, err
}

// store replaces the subscriptions of c, unless a later read is stored already. It runs in a
// transaction, in which the update of the customer also makes concurrent calls wait.
func (st *state) store(ctx context.Context, c *customer, version int64, subs []Subscription) error {
	n, err := db.Table("billing_customers").Where(db.Eq("id", c.ID), db.LT("synced", version)).
		Update(ctx, db.Values{"synced": version, "updated_at": core.Now(ctx)})
	if err != nil || n == 0 {
		return err
	}
	if _, err := db.Table("billing_subscriptions").Where(db.Eq("billing_customer_id", c.ID)).Delete(ctx); err != nil {
		return err
	}
	for _, s := range subs {
		prices, err := channel.MarshalJSON(s.Prices)
		if err != nil {
			return err
		}
		v := db.Values{
			"billing_customer_id": c.ID, "provider_id": s.ID, "status": string(s.Status),
			"prices": string(prices), "created_at": s.CreatedAt,
		}
		if s.TrialEndsAt != nil {
			v["trial_ends_at"] = *s.TrialEndsAt
		}
		if s.EndsAt != nil {
			v["ends_at"] = *s.EndsAt
		}
		if err := db.Table("billing_subscriptions").Insert(ctx, v); err != nil {
			return err
		}
	}
	return nil
}

// sync copies the subscriptions of c from the provider and returns them.
func (st *state) sync(ctx context.Context, c *customer) ([]Subscription, error) {
	version, subs, err := st.fetch(ctx, c)
	if err != nil {
		return nil, err
	}
	return subs, db.Transaction(ctx, func(ctx context.Context) error { return st.store(ctx, c, version, subs) })
}

// record stores the ID of an event and reports whether it is new.
func (st *state) record(ctx context.Context, id, kind string) (bool, error) {
	res, err := db.Exec(ctx, `INSERT INTO billing_events (provider, event_id, type, created_at)
		VALUES ($1, $2, $3, $4) ON CONFLICT DO NOTHING`, st.cfg.Driver, id, kind, core.Now(ctx))
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// eventsKept is how long billing_events remembers an event, much longer than a provider
// sends it again.
const eventsKept = 90 * 24 * time.Hour

// PruneOutput is the output of Prune.
type PruneOutput struct {
	Deleted int64 `json:"deleted"`
}

// Prune is a command that deletes the events older than 90 days from billing_events, which
// only serve to recognize the ones a provider sends again:
//
//	a.Cron("@daily").CLI("billing:prune").Command(billing.Prune)
//
//origo:ignore unregistered
func Prune(ctx context.Context, _ core.NoInput) (PruneOutput, core.NoErrors) {
	n, err := db.Table("billing_events").Where(db.LT("created_at", core.Now(ctx).Add(-eventsKept))).Delete(ctx)
	return PruneOutput{n}, err
}
