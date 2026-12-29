// Package postgres is the PostgreSQL driver of origo/database, on pgx's
// database/sql adapter. It is a separate module so the root module keeps no
// dependencies:
//
//	import _ "github.com/go-origo/origo/database/postgres" // in bootstrap
//
// with DATABASE_URL=postgres://user:password@host:5432/name. It accepts the
// postgres and postgresql schemes and any pgx connection parameter. No global
// database/sql driver name is registered.
package postgres

import (
	"bytes"
	"context"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/stdlib"

	db "github.com/go-origo/origo/database"
)

// Driver connects origo/database to PostgreSQL.
var Driver = db.RegisterDriver(db.Driver{
	Name:     "postgres",
	Schemes:  []string{"postgres", "postgresql"},
	Dialect:  db.Postgres,
	Connect:  connect,
	Check:    check,
	SQLState: sqlState,
})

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
	return stdlib.GetConnector(*cfg, stdlib.OptionAfterConnect(exactJSON)), nil
}

// exactJSON keeps the numbers of JSON array parameters. pgx decodes a jsonb[] given as
// text to encode it again in binary, and its default codec reads numbers as float64,
// which changes integers over 2^53.
func exactJSON(_ context.Context, c *pgx.Conn) error {
	unmarshal := func(data []byte, v any) error {
		d := json.NewDecoder(bytes.NewReader(data))
		d.UseNumber()
		if err := d.Decode(v); err != nil {
			return err
		}
		if _, err := d.Token(); !errors.Is(err, io.EOF) {
			return errors.New("more than one JSON value")
		}
		return nil
	}
	m := c.TypeMap()
	js := &pgtype.Type{Name: "json", OID: pgtype.JSONOID, Codec: &pgtype.JSONCodec{Marshal: json.Marshal, Unmarshal: unmarshal}}
	jsb := &pgtype.Type{Name: "jsonb", OID: pgtype.JSONBOID, Codec: &pgtype.JSONBCodec{Marshal: json.Marshal, Unmarshal: unmarshal}}
	m.RegisterType(js)
	m.RegisterType(jsb)
	m.RegisterType(&pgtype.Type{Name: "_json", OID: pgtype.JSONArrayOID, Codec: &pgtype.ArrayCodec{ElementType: js}})
	m.RegisterType(&pgtype.Type{Name: "_jsonb", OID: pgtype.JSONBArrayOID, Codec: &pgtype.ArrayCodec{ElementType: jsb}})
	return nil
}

func sqlState(err error) string {
	var e *pgconn.PgError
	if errors.As(err, &e) {
		return e.Code
	}
	return ""
}
