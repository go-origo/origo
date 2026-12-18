// Package postgres is the PostgreSQL driver of origo/database, on pgx's
// database/sql adapter. It is a separate module so the root module keeps no
// dependencies:
//
//	origo.Section[db.Config](cfg).Drivers = []db.Driver{postgres.Driver}
//
// with DATABASE_URL=postgres://user:password@host:5432/name. It accepts the
// postgres and postgresql schemes and any pgx connection parameter. No global
// database/sql driver name is registered.
package postgres

import (
	"database/sql/driver"
	"errors"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/stdlib"

	db "github.com/go-origo/origo/database"
)

// Driver connects origo/database to PostgreSQL.
var Driver = db.Driver{
	Name:     "postgres",
	Schemes:  []string{"postgres", "postgresql"},
	Dialect:  db.Postgres,
	Connect:  connect,
	Check:    check,
	SQLState: sqlState,
}

func check(url string) error {
	_, err := connect(url)
	return err
}

func connect(url string) (driver.Connector, error) {
	cfg, err := pgx.ParseConfig(url)
	if err != nil {
		// pgx's message can quote the URL, password included.
		return nil, errors.New("postgres: invalid URL")
	}
	return stdlib.GetConnector(*cfg), nil
}

func sqlState(err error) string {
	var e *pgconn.PgError
	if errors.As(err, &e) {
		return e.Code
	}
	return ""
}
