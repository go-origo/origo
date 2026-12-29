package sqlitetest

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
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
	"github.com/go-origo/origo/ws"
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

//nolint:contextcheck // the database module lives in the app ctx
func (s inApp) DestroyOthers(_ context.Context, userID, except string) error {
	return s.Store.(session.UserSessions).DestroyOthers(s.ctx, userID, except)
}

type target struct {
	url    string
	driver db.Driver
}

// sessionTargets are the databases the session tests run on.
func sessionTargets(t *testing.T) map[string]target {
	targets := map[string]target{
		"sqlite file":   {"sqlite://" + filepath.ToSlash(filepath.Join(t.TempDir(), "app.db")), sqlite.Driver},
		"sqlite memory": {sqlite.Memory, sqlite.Driver},
	}
	if dsn := os.Getenv("ORIGO_TEST_POSTGRES_DSN"); dsn != "" {
		targets["postgres"] = target{dsn, postgres.Driver}
	}
	return targets
}

func TestDatabaseSessions(t *testing.T) {
	type me struct{ User, Theme string }
	for name, target := range sessionTargets(t) {
		t.Run(name, func(t *testing.T) {
			const table = "web_sessions"
			clock := origotest.FreezeTime(time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC))
			opts, d := dbtest.Isolate(t, origo.Options[core.App]{
				Env:    origo.NewEnv(map[string]string{"DATABASE_URL": target.url, "SESSION_DRIVER": "database", "SESSION_URL": table}),
				Config: origo.Config{Channels: []core.Channel{web.New(web.Config{})}},
				Configure: func(cfg *origo.Config, _ *origo.Env) {
					origo.Section[db.Config](cfg).Drivers = []db.Driver{target.driver}
					origo.Section[session.Config](cfg).Drivers = []session.Driver{database.Driver}
				},
				Register: func(a *core.App) {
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

// A session read inside a transaction must not need a second connection, or calls
// that hold the whole pool wait for each other forever.
func TestWebSocketSessionInATransaction(t *testing.T) {
	type out struct{ User string }
	for name, target := range sessionTargets(t) {
		t.Run(name, func(t *testing.T) {
			opts, d := dbtest.Isolate(t, origo.Options[core.App]{
				Env: origo.NewEnv(map[string]string{
					"DATABASE_URL": target.url, "DATABASE_MAX_CONNECTIONS": "1", "DATABASE_MAX_IDLE_CONNECTIONS": "1",
					"SESSION_DRIVER": "database",
				}),
				Config: origo.Config{Channels: []core.Channel{web.New(web.Config{}), ws.New(ws.Config{})}},
				Configure: func(cfg *origo.Config, _ *origo.Env) {
					origo.Section[db.Config](cfg).Drivers = []db.Driver{target.driver}
					origo.Section[session.Config](cfg).Drivers = []session.Driver{database.Driver}
				},
				Register: func(a *core.App) {
					a.HTTP("POST /login").Command(func(ctx context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
						if err := session.SetUser(ctx, "7"); err != nil {
							t.Error(err)
						}
						return core.NoOutput{}, nil
					})
					a.WS("me").Command(func(ctx context.Context, _ core.NoInput) (out, core.NoErrors) {
						var o out
						if err := db.Transaction(ctx, func(tx context.Context) error {
							o.User = session.UserID(tx)
							return nil
						}); err != nil {
							t.Error(err)
						}
						return o, nil
					})
				},
			})
			app, err := origo.New(opts)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = app.Close(context.Background()) })
			if err := d.Run(database.CreateTable); err != nil {
				t.Fatal(err)
			}
			h, err := web.Handler(app)
			if err != nil {
				t.Fatal(err)
			}
			srv := httptest.NewServer(h)
			t.Cleanup(srv.Close)
			res := send(t, http.MethodPost, srv.URL+"/login", nil)
			cookie, _, _ := strings.Cut(res.Header.Get("Set-Cookie"), ";")
			if reply := wsOnce(t, srv.URL+"/ws", cookie, `{"id":1,"method":"me"}`); !strings.Contains(reply, `"User":"7"`) {
				t.Errorf("reply = %s", reply)
			}
		})
	}
}

func send(t *testing.T, method, url string, header map[string]string) *http.Response {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), method, url, http.NoBody)
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range header {
		req.Header.Set(k, v)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = res.Body.Close() })
	return res
}

// wsOnce opens a WebSocket, sends msg as one masked text frame (RFC 6455, zero
// mask, at most 125 bytes) and returns a reply that short.
func wsOnce(t *testing.T, url, cookie, msg string) string {
	t.Helper()
	res := send(t, http.MethodGet, url, map[string]string{
		"Cookie": cookie, "Connection": "Upgrade", "Upgrade": "websocket",
		"Sec-WebSocket-Version": "13", "Sec-WebSocket-Key": "AAAAAAAAAAAAAAAAAAAAAA==",
	})
	conn, ok := res.Body.(io.ReadWriteCloser)
	if !ok {
		t.Fatalf("handshake = %s", res.Status)
	}
	if _, err := conn.Write(append([]byte{0x81, 0x80 | byte(len(msg)), 0, 0, 0, 0}, msg...)); err != nil {
		t.Fatal(err)
	}
	// Closing the connection also ends a call that is stuck.
	timer := time.AfterFunc(5*time.Second, func() { _ = conn.Close() })
	defer timer.Stop()
	var head [2]byte
	if _, err := io.ReadFull(conn, head[:]); err != nil {
		t.Fatalf("no reply: %v", err)
	}
	reply := make([]byte, head[1]&0x7f)
	if _, err := io.ReadFull(conn, reply); err != nil {
		t.Fatal(err)
	}
	_ = conn.Close()
	return string(reply)
}

// The sessions stay in the default database on a ctx of a named connection.
func TestDatabaseSessionsIgnoreTheNamedConnection(t *testing.T) {
	dir := filepath.ToSlash(t.TempDir())
	client := origotest.New(t, origo.Options[core.App]{
		Env: origo.NewEnv(map[string]string{
			"DATABASE_URL": "sqlite://" + dir + "/app.db", "DATABASE_CONNECTIONS": "reports",
			"DATABASE_REPORTS_URL": "sqlite://" + dir + "/reports.db",
		}),
		Config: origo.Config{Channels: []core.Channel{web.New(web.Config{})}},
		Configure: func(cfg *origo.Config, _ *origo.Env) {
			origo.Section[db.Config](cfg).Drivers = []db.Driver{sqlite.Driver}
		},
		Register: func(a *core.App) {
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
