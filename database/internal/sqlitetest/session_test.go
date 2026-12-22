package sqlitetest

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/core"
	db "github.com/go-origo/origo/database"
	"github.com/go-origo/origo/database/dbtest"
	"github.com/go-origo/origo/database/postgres"
	"github.com/go-origo/origo/database/schema"
	"github.com/go-origo/origo/database/sqlite"
	"github.com/go-origo/origo/session"
	"github.com/go-origo/origo/session/database"
	"github.com/go-origo/origo/session/sessiontest"
	origotest "github.com/go-origo/origo/testing"
	"github.com/go-origo/origo/web"
)

// inApp is a store whose calls use the ctx of an app invocation, where the database
// module lives, in place of the test's.
type inApp struct {
	session.Store
	ctx context.Context
}

//nolint:contextcheck // the database module lives in the app ctx
func (s inApp) Read(_ context.Context, id string) ([]byte, bool, error) {
	return s.Store.Read(s.ctx, id)
}

//nolint:contextcheck // the database module lives in the app ctx
func (s inApp) Create(_ context.Context, id string, rec session.Record) error {
	return s.Store.Create(s.ctx, id, rec)
}

//nolint:contextcheck // the database module lives in the app ctx
func (s inApp) Update(_ context.Context, id string, rec session.Record) (bool, error) {
	return s.Store.Update(s.ctx, id, rec)
}

//nolint:contextcheck // the database module lives in the app ctx
func (s inApp) Delete(_ context.Context, id string) (bool, error) { return s.Store.Delete(s.ctx, id) }

func TestDatabaseSessions(t *testing.T) {
	targets := map[string]struct {
		url    string
		driver db.Driver
	}{
		"sqlite file":   {"sqlite://" + filepath.ToSlash(filepath.Join(t.TempDir(), "app.db")), sqlite.Driver},
		"sqlite memory": {sqlite.Memory, sqlite.Driver},
	}
	if dsn := os.Getenv("ORIGO_TEST_POSTGRES_DSN"); dsn != "" {
		targets["postgres"] = struct {
			url    string
			driver db.Driver
		}{dsn, postgres.Driver}
	}
	type me struct{ User, Theme string }
	for name, target := range targets {
		t.Run(name, func(t *testing.T) {
			const table = "web_sessions"
			clock := origotest.FreezeTime(time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC))
			opts, d := dbtest.Isolate(t, origo.Options[core.App]{
				Env:    origo.NewEnv(map[string]string{"DATABASE_URL": target.url, "SESSION_DRIVER": "database", "SESSION_URL": table}),
				Config: origo.Config{HTTP: &web.Config{}},
				Configure: func(cfg *origo.Config, _ *origo.Env) {
					origo.Section[db.Config](cfg).Drivers = []db.Driver{target.driver}
					origo.Section[session.Config](cfg).Drivers = []session.Driver{database.Driver}
				},
				Routes: func(a *core.App) {
					a.HTTP("POST /login").Command(func(ctx context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
						session.Put(ctx, "theme", "dark")
						if err := session.SetUser(ctx, "7"); err != nil {
							t.Error(err)
						}
						return core.NoOutput{}, nil
					})
					a.HTTP("GET /me").Command(func(ctx context.Context, _ core.NoInput) (me, core.NoErrors) {
						return me{session.UserID(ctx), session.ValueOr(ctx, "theme", "none")}, nil
					})
				},
			})
			client := origotest.New(t, opts, origotest.WithClock(clock))
			run := func(f func(context.Context) error) {
				t.Helper()
				if err := d.Run(f); err != nil {
					t.Fatal(err)
				}
			}
			run(database.CreateTable)
			run(database.DropTable)
			run(func(ctx context.Context) error { return schema.Create(ctx, table, database.Table) })
			store, err := database.Driver.Open(table, "")
			if err != nil {
				t.Fatal(err)
			}
			run(func(ctx context.Context) error {
				sessiontest.Run(t, func(*testing.T) session.Store { return inApp{store, ctx} }) //nolint:contextcheck // the database module lives in the app ctx
				return nil
			})

			login := func() *sessiontest.Browser {
				b := sessiontest.NewBrowser(client)
				b.HTTP("GET /me").OK().JSON("User", "")
				b.HTTP("POST /login").OK()
				b.HTTP("GET /me").OK().JSON("User", "7").JSON("Theme", "dark")
				return b
			}
			laptop, phone := login(), login()
			run(func(ctx context.Context) error {
				var rows []struct {
					IPAddress string
					ExpiresAt time.Time
				}
				if err := db.Table(table).Select("ip_address", "expires_at").Where(db.Eq("user_id", "7")).Get(ctx, &rows); err != nil {
					return err
				}
				if len(rows) != 2 || rows[0].IPAddress != "192.0.2.1" || !rows[0].ExpiresAt.Equal(clock.Now().Add(2*time.Hour)) {
					t.Errorf("rows = %+v", rows)
				}
				if _, err := database.DestroyByUser(ctx, table, ""); err == nil {
					t.Error(`DestroyByUser("") succeeded`)
				}
				n, err := database.DestroyByUser(ctx, table, "7")
				if n != 2 {
					t.Errorf("DestroyByUser = %d", n)
				}
				return err
			})
			laptop.HTTP("GET /me").OK().JSON("User", "")
			phone.HTTP("GET /me").OK().JSON("User", "")

			login()
			clock.Travel(time.Hour)
			b := login()
			clock.Travel(time.Hour)
			run(func(ctx context.Context) error {
				n, err := database.Prune(ctx, table)
				if n != 1 {
					t.Errorf("Prune = %d", n)
				}
				return err
			})
			b.HTTP("GET /me").OK().JSON("User", "7")

			if name == "postgres" { // SQLite has one writer, so nothing writes outside a transaction
				errRollback := errors.New("roll back")
				now := clock.Now()
				run(func(ctx context.Context) error {
					err := db.Transaction(ctx, func(tx context.Context) error {
						if err := store.Create(tx, "kept", session.Record{Payload: []byte("x"), CreatedAt: now, LastActivity: now, ExpiresAt: now}); err != nil {
							return err
						}
						return errRollback
					})
					if !errors.Is(err, errRollback) {
						return err
					}
					if _, ok, err := store.Read(ctx, "kept"); !ok || err != nil {
						t.Errorf("after a rollback Read = %v, %v", ok, err)
					}
					return nil
				})
			}
		})
	}
}

// The sessions stay in the default database on a ctx of a named connection.
func TestDatabaseSessionsIgnoreTheNamedConnection(t *testing.T) {
	dir := filepath.ToSlash(t.TempDir())
	client := origotest.New(t, origo.Options[core.App]{
		Env: origo.NewEnv(map[string]string{
			"DATABASE_URL": "sqlite://" + dir + "/app.db", "DATABASE_CONNECTIONS": "reports",
			"DATABASE_REPORTS_URL": "sqlite://" + dir + "/reports.db",
		}),
		Config: origo.Config{HTTP: &web.Config{}},
		Configure: func(cfg *origo.Config, _ *origo.Env) {
			origo.Section[db.Config](cfg).Drivers = []db.Driver{sqlite.Driver}
		},
		Routes: func(a *core.App) {
			a.HTTP("POST /x").Command(func(ctx context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
				check := func(err error) {
					t.Helper()
					if err != nil {
						t.Error(err)
					}
				}
				check(database.CreateTable(ctx))
				store, err := database.Driver.Open("", "")
				check(err)
				reports := db.Connection(ctx, "reports")
				now := time.Now().UTC()
				rec := session.Record{UserID: "7", Payload: []byte("x"), CreatedAt: now, LastActivity: now, ExpiresAt: now}
				check(store.Create(reports, "id", rec))
				if _, ok, err := store.Read(reports, "id"); !ok || err != nil {
					t.Errorf("Read = %v, %v", ok, err)
				}
				if ok, err := store.Update(reports, "id", rec); !ok || err != nil {
					t.Errorf("Update = %v, %v", ok, err)
				}
				if ok, err := store.Delete(reports, "id"); !ok || err != nil {
					t.Errorf("Delete = %v, %v", ok, err)
				}
				check(store.Create(reports, "expired", rec))
				if n, err := database.Prune(reports, "sessions"); n != 1 || err != nil {
					t.Errorf("Prune = %d, %v", n, err)
				}
				check(store.Create(reports, "user", rec))
				if n, err := database.DestroyByUser(reports, "sessions", "7"); n != 1 || err != nil {
					t.Errorf("DestroyByUser = %d, %v", n, err)
				}
				return core.NoOutput{}, nil
			})
		},
	})
	client.HTTP("POST /x").OK()
}
