package dbtest

import (
	"context"
	"database/sql/driver"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/core"
	db "github.com/go-origo/origo/database"
)

type fake struct {
	mu            sync.Mutex
	urls, queries []string
}
type fakeConnector struct{ f *fake }

func (c fakeConnector) Connect(context.Context) (driver.Conn, error) { return fakeConn{c.f}, nil }
func (c fakeConnector) Driver() driver.Driver                        { return fakeDriver{c.f} }

type fakeDriver struct{ f *fake }

func (d fakeDriver) Open(string) (driver.Conn, error) { return fakeConn{d.f}, nil }

type fakeConn struct{ f *fake }

func (c fakeConn) Prepare(string) (driver.Stmt, error) { return nil, driver.ErrSkip }
func (c fakeConn) Close() error                        { return nil }
func (c fakeConn) Begin() (driver.Tx, error)           { return nil, driver.ErrSkip }
func (c fakeConn) ExecContext(_ context.Context, q string, _ []driver.NamedValue) (driver.Result, error) {
	c.f.mu.Lock()
	defer c.f.mu.Unlock()
	c.f.queries = append(c.f.queries, q)
	return driver.RowsAffected(1), nil
}
func TestIsolateConnections(t *testing.T) {
	for _, tc := range []struct {
		name  string
		def   bool
		named bool
	}{{"default", true, false}, {"named", false, true}, {"both", true, true}} {
		t.Run(tc.name, func(t *testing.T) {
			f := &fake{}
			original := map[string]string{}
			if tc.named {
				original["a"] = "fake://host/db"
				original["b"] = "fake://host/db"
			}
			t.Run("isolated", func(t *testing.T) {
				opts, d := Isolate(t, origo.Options[core.App]{Env: origo.NewEnv(nil), Configure: func(cfg *origo.Config, _ *origo.Env) {
					c := origo.Section[db.Config](cfg)
					if tc.def {
						c.URL = "fake://host/db"
					}
					c.Connections = original
					c.Drivers = []db.Driver{{Name: "fake", Schemes: []string{"fake"}, Dialect: db.Postgres, Connect: func(u string) (driver.Connector, error) {
						f.mu.Lock()
						defer f.mu.Unlock()
						f.urls = append(f.urls, u)
						return fakeConnector{f}, nil
					}}}
				}})
				app, err := origo.New(opts)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = app.Close(context.Background()) })
				if err := d.Run(func(ctx context.Context) error {
					if tc.def {
						if _, err := db.Exec(ctx, "SELECT 1"); err != nil {
							return err
						}
					}
					if tc.named {
						_, err := db.Exec(db.Connection(ctx, "a"), "INSERT x")
						return err
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				if s := d.Stats(); s.Selects != boolInt(tc.def) || s.Writes != boolInt(tc.named) {
					t.Fatalf("stats: %+v", s)
				}
				seen := map[string]bool{}
				for _, raw := range f.urls {
					u, _ := url.Parse(raw)
					if p := u.Query().Get("search_path"); p != "" {
						seen[p] = true
					}
				}
				if tc.def && !seen[d.Schema] {
					t.Fatal("default search path missing")
				}
				for _, schema := range d.Schemas {
					if !seen[schema] || schema == d.Schema {
						t.Fatal("named search path missing")
					}
				}
			})
			creates, drops := 0, 0
			for _, q := range f.queries {
				if strings.HasPrefix(q, "CREATE SCHEMA") {
					creates++
				}
				if strings.HasPrefix(q, "DROP SCHEMA") {
					drops++
				}
			}
			want := boolInt(tc.def) + 2*boolInt(tc.named)
			if creates != want || drops != want {
				t.Fatalf("create=%d drop=%d want=%d", creates, drops, want)
			}
			if tc.named && original["a"] != "fake://host/db" {
				t.Fatal("caller map mutated")
			}
		})
	}
}
func boolInt(v bool) int {
	if v {
		return 1
	}
	return 0
}
