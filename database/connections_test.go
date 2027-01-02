package db_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/core"
	db "github.com/go-origo/origo/database"
)

// twoConns is an app whose default connection records in def and whose
// "analytics" connection, configured from the environment, in other.
func twoConns(t *testing.T) (h *harness, def, other *recorder) {
	t.Helper()
	def, other = &recorder{}, &recorder{}
	h = &harness{t: t, rec: def}
	second := fakeDriver(other)
	second.Name, second.Schemes = "fake2", []string{"fake2"}
	app, err := origo.New(origo.Options[core.App]{
		Env: origo.NewEnv(map[string]string{
			"DATABASE_URL":           "fake://h/main",
			"DATABASE_CONNECTIONS":   "analytics",
			"DATABASE_ANALYTICS_URL": "fake2://user:hunter2@h2/stats",
		}),
		Configure: func(cfg *origo.Config, _ *origo.Env) {
			origo.Section[db.Config](cfg).Drivers = []db.Driver{fakeDriver(def), second}
		},
		Register: func(a *core.App) {
			h.cmd = a.Command(func(ctx context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
				h.err = h.body(ctx)
				return core.NoOutput{}, nil
			})
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	h.app = app
	t.Cleanup(func() { _ = app.Close(context.Background()) })
	return h, def, other
}

func TestNamedConnections(t *testing.T) {
	h, def, other := twoConns(t)
	err := h.run(func(ctx context.Context) error {
		stats := db.Connection(ctx, "analytics")
		if _, err := db.Exec(stats, "SELECT 1"); err != nil {
			return err
		}
		if _, err := db.Exec(db.Connection(ctx, "nope"), "SELECT 1"); !errors.Is(err, db.ErrUnknownConnection) {
			t.Errorf("unknown connection: %v", err)
		}
		return db.Transaction(ctx, func(tx context.Context) error {
			if _, err := db.Exec(tx, "INSERT main"); err != nil {
				return err
			}
			// Another connection runs outside the default transaction, and
			// its own transaction commits on its own.
			if _, err := db.Exec(db.Connection(tx, "analytics"), "INSERT pool"); err != nil {
				return err
			}
			return db.Transaction(db.Connection(tx, "analytics"), func(tx2 context.Context) error {
				_, err := db.Exec(tx2, "INSERT stats")
				return err
			})
		})
	})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := def.statements(), []string{"BEGIN", "INSERT main", "COMMIT"}; !slices.Equal(got, want) {
		t.Errorf("default = %q, want %q", got, want)
	}
	if got, want := other.statements(), []string{"SELECT 1", "INSERT pool", "BEGIN", "INSERT stats", "COMMIT"}; !slices.Equal(got, want) {
		t.Errorf("analytics = %q, want %q", got, want)
	}
}

func TestNamedConnectionValidation(t *testing.T) {
	for name, conns := range map[string]map[string]string{
		"bad name":   {"Bad-Name": "fake://h/d"},
		"empty URL":  {"stats": ""},
		"bad scheme": {"stats": "nope://h/d"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := origo.New(origo.Options[core.App]{
				Env: origo.NewEnv(nil),
				Configure: func(cfg *origo.Config, _ *origo.Env) {
					c := origo.Section[db.Config](cfg)
					c.Drivers = []db.Driver{fakeDriver(&recorder{})}
					c.Connections = conns
				},
			})
			if err == nil {
				t.Fatal("New succeeded")
			}
			if strings.Contains(err.Error(), "fake://") {
				t.Errorf("error quotes the URL: %v", err)
			}
		})
	}
}

func TestPoolDefaults(t *testing.T) {
	for _, tc := range []struct {
		name              string
		env               map[string]string
		configure         func(*db.Config)
		wantMax, wantIdle int
		wantErr           bool
	}{
		{"defaults", nil, nil, 10, 10, false},
		{"lower max", map[string]string{"DATABASE_MAX_CONNECTIONS": "4"}, nil, 4, 4, false},
		{"lower max in configure", nil, func(c *db.Config) { c.MaxConnections = 4 }, 4, 4, false},
		{"empty idle inherits", map[string]string{"DATABASE_MAX_CONNECTIONS": "4", "DATABASE_MAX_IDLE_CONNECTIONS": ""}, nil, 4, 4, false},
		{"explicit below default", map[string]string{"DATABASE_MAX_CONNECTIONS": "4", "DATABASE_MAX_IDLE_CONNECTIONS": "9"}, nil, 4, 9, true},
		{"explicit default", map[string]string{"DATABASE_MAX_CONNECTIONS": "4", "DATABASE_MAX_IDLE_CONNECTIONS": "10"}, nil, 4, 10, true},
		{"explicit zero", map[string]string{"DATABASE_MAX_IDLE_CONNECTIONS": "0"}, nil, 10, 0, false},
		{"explicit negative", map[string]string{"DATABASE_MAX_IDLE_CONNECTIONS": "-1"}, nil, 10, -1, true},
		{"explicit placeholder", map[string]string{"DATABASE_MAX_IDLE_CONNECTIONS": "-1073741824"}, nil, 10, -1, true},
		{"explicit placeholder in a pool", map[string]string{"DATABASE_CONNECTIONS": "stats", "DATABASE_STATS_URL": "fake://host/stats", "DATABASE_STATS_MAX_IDLE_CONNECTIONS": "-1073741824"}, nil, 10, 10, true},
		{"explicit default with configure max", map[string]string{"DATABASE_MAX_IDLE_CONNECTIONS": "10"}, func(c *db.Config) { c.MaxConnections = 4 }, 4, 10, true},
		{"explicit above default", map[string]string{"DATABASE_MAX_CONNECTIONS": "4", "DATABASE_MAX_IDLE_CONNECTIONS": "11"}, nil, 4, 11, true},
		{"too many idle", map[string]string{"DATABASE_MAX_CONNECTIONS": "4", "DATABASE_MAX_IDLE_CONNECTIONS": "20"}, nil, 4, 20, true},
		{"configure below default", nil, func(c *db.Config) { c.MaxConnections, c.MaxIdleConnections = 4, 9 }, 4, 9, true},
		{"configure default", nil, func(c *db.Config) { c.MaxConnections, c.MaxIdleConnections = 4, 10 }, 4, 10, true},
		{"configure above default", nil, func(c *db.Config) { c.MaxConnections, c.MaxIdleConnections = 4, 11 }, 4, 11, true},
		{"configure default with env max", map[string]string{"DATABASE_MAX_CONNECTIONS": "4"}, func(c *db.Config) { c.MaxIdleConnections = 10 }, 4, 10, true},
		{"configure default that fits", nil, func(c *db.Config) { c.MaxConnections, c.MaxIdleConnections = 20, 10 }, 20, 10, false},
		{"configure zero", nil, func(c *db.Config) { c.MaxConnections, c.MaxIdleConnections = 4, 0 }, 4, 0, false},
		{"configure negative", nil, func(c *db.Config) { c.MaxIdleConnections = -1 }, 10, -1, true},
		{"configure over env", map[string]string{"DATABASE_MAX_CONNECTIONS": "4", "DATABASE_MAX_IDLE_CONNECTIONS": "10"}, func(c *db.Config) { c.MaxIdleConnections = 2 }, 4, 2, false},
		{"configure replaces the section", nil, func(c *db.Config) {
			*c = db.Config{URL: c.URL, Drivers: c.Drivers, MaxConnections: 4, MaxLifetime: c.MaxLifetime, MaxIdleTime: c.MaxIdleTime}
		}, 4, 0, false},
		{"configure copies the limit to a pool", nil, func(c *db.Config) {
			c.Connections = map[string]string{"stats": "fake://host/stats"}
			c.ConnectionPools = map[string]db.PoolConfig{"stats": {MaxConnections: new(3), MaxIdleConnections: new(c.MaxIdleConnections)}}
		}, 10, 10, false},
		{"explicit default in a pool", nil, func(c *db.Config) {
			c.Connections = map[string]string{"stats": "fake://host/stats"}
			c.ConnectionPools = map[string]db.PoolConfig{"stats": {MaxConnections: new(4), MaxIdleConnections: new(10)}}
		}, 10, 10, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var c *db.Config
			app, err := origo.New(origo.Options[core.App]{
				Env: origo.NewEnv(tc.env),
				Configure: func(cfg *origo.Config, _ *origo.Env) {
					c = origo.Section[db.Config](cfg)
					c.URL = "fake://host/db"
					c.Drivers = []db.Driver{fakeDriver(&recorder{})}
					if tc.configure != nil {
						tc.configure(c)
					}
				},
			})
			if app != nil {
				defer app.Close(t.Context())
			}
			if tc.wantErr {
				if err == nil || !strings.Contains(err.Error(), "MaxIdleConnections") && !strings.Contains(err.Error(), "invalid pool limits") {
					t.Fatalf("New = %v, want an idle limit error", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if c.MaxConnections != tc.wantMax || c.MaxIdleConnections != tc.wantIdle ||
				c.MaxLifetime != 30*time.Minute || c.MaxIdleTime != 5*time.Minute {
				t.Errorf("pool = %d/%d/%v/%v, want %d/%d/30m/5m",
					c.MaxConnections, c.MaxIdleConnections, c.MaxLifetime, c.MaxIdleTime, tc.wantMax, tc.wantIdle)
			}
		})
	}
}

func TestNamedPoolValidation(t *testing.T) {
	zero, one, three, negative := 0, 1, 3, -1
	for _, tc := range []struct {
		name      string
		pools     map[string]db.PoolConfig
		wantError bool
	}{
		{"unknown", map[string]db.PoolConfig{"missing": {}}, true},
		{"zero max", map[string]db.PoolConfig{"stats": {MaxConnections: &zero}}, true},
		{"negative idle", map[string]db.PoolConfig{"stats": {MaxIdleConnections: &negative}}, true},
		{"too many idle", map[string]db.PoolConfig{"stats": {MaxConnections: &one, MaxIdleConnections: &three}}, true},
		{"clamped inheritance", map[string]db.PoolConfig{"stats": {MaxConnections: &one}}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			app, err := origo.New(origo.Options[core.App]{Env: origo.NewEnv(nil), Configure: func(cfg *origo.Config, _ *origo.Env) {
				c := origo.Section[db.Config](cfg)
				c.Drivers = []db.Driver{fakeDriver(&recorder{})}
				c.Connections = map[string]string{"stats": "fake://host/db"}
				c.ConnectionPools = tc.pools
			}})
			if (err != nil) != tc.wantError {
				t.Fatalf("New: %v", err)
			}
			if app != nil {
				_ = app.Close(context.Background())
			}
		})
	}
}

func TestNamedPoolEnvironment(t *testing.T) {
	for _, tc := range []struct {
		name, value         string
		override, wantError bool
	}{
		{"valid", "1", false, false}, {"empty inherits default", "", false, false}, {"invalid", "0", false, true}, {"configure overrides", "0", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			app, err := origo.New(origo.Options[core.App]{Env: origo.NewEnv(map[string]string{"DATABASE_CONNECTIONS": "stats", "DATABASE_STATS_URL": "fake://host/db", "DATABASE_STATS_MAX_CONNECTIONS": tc.value, "DATABASE_STATS_MAX_IDLE_CONNECTIONS": "0", "DATABASE_STATS_MAX_LIFETIME": "0s", "DATABASE_STATS_MAX_IDLE_TIME": "1s"}), Configure: func(cfg *origo.Config, _ *origo.Env) {
				c := origo.Section[db.Config](cfg)
				c.Drivers = []db.Driver{fakeDriver(&recorder{})}
				if tc.override {
					p := c.ConnectionPools["stats"]
					n := 2
					p.MaxConnections = &n
					c.ConnectionPools["stats"] = p
				}
			}})
			if (err != nil) != tc.wantError {
				t.Fatalf("New: %v", err)
			}
			if app != nil {
				_ = app.Close(context.Background())
			}
		})
	}
}
