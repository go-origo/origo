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
	"io/fs"
	"strings"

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

// check parses url as connect does. A TLS or service file the URL names
// that cannot be read is no error here: it lives where the app connects, and
// env:check can run elsewhere, such as in CI. The URL is parsed again with
// the TLS files cleared (a repeated parameter overrides the first), so the
// settings read after them are still checked.
func check(url string) error {
	_, err := pgx.ParseConfig(url)
	if _, ok := errors.AsType[*fs.PathError](err); ok {
		sep := "?"
		if strings.Contains(url, "?") {
			sep = "&"
		}
		_, err = pgx.ParseConfig(url + sep + "sslrootcert=&sslcert=&sslkey=")
		if _, ok := errors.AsType[*fs.PathError](err); ok {
			return nil
		}
	}
	if err != nil {
		return errors.New("postgres: invalid URL")
	}
	return nil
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
