package tracing_test

import (
	"context"
	"database/sql/driver"
	"encoding/json/v2"
	"errors"
	"fmt"
	"strings"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/core"
	db "github.com/go-origo/origo/database"
	"github.com/go-origo/origo/tracing"
	"github.com/go-origo/origo/web"
)

type app struct{ core.Core[app] }

type orders struct {
	price *core.Command[core.NoInput, core.NoOutput]
}

type order struct {
	Email string `json:"email"`
	Card  string `json:"card"`
}

type orderID struct {
	ID int `json:"id"`
}

type gatewayDown struct{ core.Unavailable[gatewayDown] }

type noSuchOrder struct{ core.NotFound[noSuchOrder] }

func price(ctx context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
	_, err := db.Exec(ctx, `UPDATE products SET seen = seen + 1 WHERE sku = 'literal-secret'`)
	return core.NoOutput{}, err
}

// newOptions returns an app that takes orders. Its database is fake.
func newOptions(env map[string]string) origo.Options[app] {
	return origo.Options[app]{
		Config: origo.Config{Name: "shop", Channels: []core.Channel{web.New(web.Config{})}},
		Env:    origo.NewEnv(env),
		Configure: func(cfg *origo.Config, _ *origo.Env) {
			c := origo.Section[db.Config](cfg)
			c.URL = "fake://shop"
			c.Drivers = []db.Driver{{Name: "fake", Schemes: []string{"fake"}, Dialect: db.Postgres,
				SQLState: func(err error) string {
					if errors.Is(err, errDuplicate) {
						return "23505"
					}
					return ""
				},
				Connect: func(string) (driver.Connector, error) { return fakeDB{}, nil }}}
		},
		Register: func(a *app) {
			a.HTTP("POST /orders").Command(orders{a.Command(price)}.place)
			a.HTTP("GET /orders/{id}").Command(track)
		},
	}
}

func (o orders) place(ctx context.Context, in order) (orderID, core.NoErrors) {
	if _, err := o.price.Call(ctx, core.NoInput{}); err != nil {
		return orderID{}, err
	}
	if _, err := db.Exec(ctx, `INSERT INTO "orders" ("email") VALUES ($1)`, in.Email); err != nil {
		return orderID{}, err
	}
	err := charge(ctx, 42)
	return orderID{42}, err
}

func track(ctx context.Context, in orderID) (core.NoOutput, core.Err2[noSuchOrder, gatewayDown]) {
	switch in.ID {
	case 1:
		return core.NoOutput{}, noSuchOrder{}
	case 2:
		return core.NoOutput{}, fmt.Errorf("track: %w", gatewayDown{})
	case 3:
		return core.NoOutput{}, errors.New("no carrier is configured")
	case 4:
		var v int
		err := json.Unmarshal([]byte(`"quoted-secret"`), &v)
		return core.NoOutput{}, fmt.Errorf("read the label: %w", err)
	case 5:
		_, err := db.Exec(ctx, "DELETE FROM orders")
		return core.NoOutput{}, err
	case 8:
		_, err := db.Exec(ctx, "UPDATE orders SET id = 1")
		return core.NoOutput{}, err
	}
	return core.NoOutput{}, nil
}

func charge(ctx context.Context, order int) error {
	_, span := tracing.Start(ctx, "charge card", "order", order)
	defer span.End()
	return nil
}

// fakeDB accepts every statement but a DELETE and one that updates orders.
type fakeDB struct{}

func (d fakeDB) Connect(context.Context) (driver.Conn, error) { return d, nil }
func (fakeDB) Driver() driver.Driver                          { return nil }
func (fakeDB) Prepare(string) (driver.Stmt, error)            { return nil, errors.New("not supported") }
func (fakeDB) Close() error                                   { return nil }
func (fakeDB) Begin() (driver.Tx, error)                      { return nil, errors.New("not supported") }
func (fakeDB) ExecContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Result, error) {
	if strings.HasPrefix(query, "DELETE") {
		return nil, sqlError{}
	}
	if strings.HasPrefix(query, "UPDATE orders") {
		return nil, errDuplicate
	}
	return driver.RowsAffected(1), nil
}

// errDuplicate is an error like SQLite's, whose code only the driver knows.
var errDuplicate = errors.New("driver-secret")

// sqlError is an error like pgx's.
type sqlError struct{}

func (sqlError) Error() string    { return "Key (email)=(driver-secret) is still referenced" }
func (sqlError) SQLState() string { return "23503" }
