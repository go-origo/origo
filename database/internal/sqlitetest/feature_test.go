package sqlitetest

import (
	"context"
	"errors"
	"maps"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/auth"
	"github.com/go-origo/origo/auth/authtest"
	"github.com/go-origo/origo/core"
	db "github.com/go-origo/origo/database"
	"github.com/go-origo/origo/database/dbtest"
	"github.com/go-origo/origo/database/model"
	"github.com/go-origo/origo/database/schema"
	"github.com/go-origo/origo/database/sqlite"
	"github.com/go-origo/origo/feature"
	"github.com/go-origo/origo/feature/featuretest"
	origotest "github.com/go-origo/origo/testing"
	"github.com/go-origo/origo/web"
)

// flagShop is an app as the documentation of origo/feature describes it.
type flagShop struct {
	core.Core[flagShop]
	auth.Auth[flagShop, customer]
}

type customer struct {
	ID   int64
	Name string
	Beta bool
}

func (customer) TableName() string         { return "customers" }
func (c customer) AuthIdentifier() string  { return strconv.FormatInt(c.ID, 10) }
func (customer) AuthPassword() string      { return "" }
func (customer) AuthRememberToken() string { return "" }

var newCheckout = feature.Define("new-checkout",
	func(_ context.Context, u *customer) (bool, error) {
		return u.Beta || u.ID%10 == 0, nil // staff and one in ten
	})

type caller struct {
	User *customer `ext:"auth"`
}

type loggedIn struct {
	User customer `ext:"auth"`
}

func user(_ context.Context, in caller) (*customer, error) { return in.User, nil }

func shopOptions(url string, drivers []db.Driver) origo.Options[flagShop] {
	return origo.Options[flagShop]{
		Env:    origo.NewEnv(map[string]string{"DATABASE_URL": url}),
		Config: origo.Config{Channels: []core.Channel{web.New(web.Config{})}},
		Configure: func(cfg *origo.Config, _ *origo.Env) {
			origo.Section[db.Config](cfg).Drivers = drivers
		},
		Register: func(a *flagShop) {
			a.With(feature.Require(newCheckout, user)).HTTP("POST /checkout").Command(func(context.Context, caller) (core.NoOutput, core.NoErrors) {
				return core.NoOutput{}, nil
			})
			a.HTTP("GET /features").Command(func(ctx context.Context, in loggedIn) (map[string]any, core.NoErrors) {
				all, err := feature.All(ctx, &in.User)
				return all, err
			})
		},
	}
}

func TestFeatures(t *testing.T) {
	as := func(u customer) origotest.RequestOption { return authtest.ActingAs(t.Context(), &u) }
	for name, target := range sessionTargets(t) {
		t.Run(name, func(t *testing.T) {
			o, d := dbtest.Isolate(t, shopOptions(target.url, []db.Driver{target.driver}))
			c := origotest.New(t, o)
			run := func(f func(context.Context) error) {
				t.Helper()
				if err := d.Run(f); err != nil {
					t.Fatal(err)
				}
			}
			ana, bob := customer{Name: "Ana", Beta: true}, customer{Name: "Bob"}
			run(func(ctx context.Context) error {
				err := schema.Create(ctx, "customers", func(t *schema.Blueprint) {
					t.ID()
					t.String("name")
					t.Boolean("beta")
				})
				return errors.Join(err, model.Create(ctx, &ana), model.Create(ctx, &bob))
			})
			run(func(ctx context.Context) error {
				_, err := newCheckout.For(&ana).Active(ctx)
				if err == nil || errors.Is(err, feature.ErrUnavailable) || !strings.Contains(err.Error(), "add feature.CreateTable to the migrations") {
					t.Errorf("Active without the table = %v", err)
				}
				return nil
			})
			run(feature.CreateTable)

			c.HTTP("POST /checkout", as(ana)).OK()
			c.HTTP("POST /checkout", as(bob)).Status(400).Code("feature_inactive")
			c.HTTP("POST /checkout").Status(400) // a guest
			c.HTTP("GET /features", as(ana)).OK().JSON("new-checkout", true)
			c.HTTP("GET /features").Status(401)
			run(func(ctx context.Context) error { return newCheckout.For(&bob).Activate(ctx) })
			c.HTTP("POST /checkout", as(bob)).OK()
			run(func(ctx context.Context) error { return newCheckout.ForEveryone().Deactivate(ctx) })
			c.HTTP("POST /checkout", as(ana)).Status(400)
			run(func(ctx context.Context) error { return newCheckout.ForEveryone().Activate(ctx) })
			c.HTTP("POST /checkout", as(bob)).OK()

			run(func(ctx context.Context) error {
				err := feature.Load(ctx, make([]*customer, 70_000), newCheckout) // guests
				many := make([]*customer, 70_000)
				for i := range many {
					many[i] = &customer{ID: int64(i + 1)}
				}
				if err := feature.Load(ctx, many, newCheckout); !errors.Is(err, db.ErrInvalidQuery) || errors.Is(err, feature.ErrUnavailable) {
					t.Errorf("Load of too many users = %v", err)
				}
				return err
			})

			// One read for many users, and none for the questions after it.
			users := []*customer{&ana, &bob}
			d.Reset()
			run(func(ctx context.Context) error {
				if err := feature.Load(ctx, users, newCheckout); err != nil {
					return err
				}
				for _, u := range users {
					if on, err := newCheckout.For(u).Active(ctx); !on || err != nil {
						t.Errorf("Active = %v, %v", on, err)
					}
				}
				return nil
			})
			if s := d.Stats(); s.Selects != 1 || s.Writes != 0 {
				t.Errorf("Load and two questions ran %v", s.Statements)
			}

			// One read for many flags too, also when one of them is paused.
			run(func(ctx context.Context) error {
				return errors.Join(drawn.For(&ana).ActivateWith(ctx, 1), drawn.For(&bob).ActivateWith(ctx, 2), newCheckout.Pause(ctx))
			})
			d.Reset()
			run(func(ctx context.Context) error {
				if err := feature.Load(ctx, users, newCheckout, drawn); err != nil {
					return err
				}
				for i, u := range users {
					on, err := newCheckout.For(u).Active(ctx)
					n, err2 := drawn.For(u).Value(ctx)
					if on || n != int64(i+1) || err != nil || err2 != nil {
						t.Errorf("answers for %s = %v, %d, %v, %v", u.Name, on, n, err, err2)
					}
				}
				return nil
			})
			if s := d.Stats(); s.Selects != 1 || s.Writes != 0 {
				t.Errorf("Load of two flags and four questions ran %v", s.Statements)
			}
			run(newCheckout.Resume)
			c.HTTP("POST /checkout", as(bob)).OK()
			run(func(ctx context.Context) error { return feature.Purge(ctx, newCheckout) })
			c.HTTP("POST /checkout", as(bob)).Status(400)
		})
	}
}

func TestFeaturesInATransaction(t *testing.T) {
	for name, target := range sessionTargets(t) {
		t.Run(name, func(t *testing.T) {
			o, d := dbtest.Isolate(t, shopOptions(target.url, []db.Driver{target.driver}))
			if _, err := origo.New(o); err != nil {
				t.Fatal(err)
			}
			rolledBack := errors.New("rolled back")
			ana := &customer{ID: 10}
			for _, f := range []func(context.Context) error{
				feature.CreateTable,
				func(ctx context.Context) error {
					err := db.Transaction(ctx, func(ctx context.Context) error {
						on, err := newCheckout.For(ana).Active(ctx)
						if err != nil || !on {
							t.Errorf("Active = %v, %v", on, err)
						}
						return rolledBack
					})
					if !errors.Is(err, rolledBack) {
						return err
					}
					names, err := feature.DatabaseStore{}.Names(ctx)
					if len(names) != 0 {
						t.Errorf("the answer outlived its transaction: %q", names)
					}
					writes := d.Stats().Writes
					// As in Laravel, the call keeps the answer that is not stored.
					if on, err := newCheckout.For(&customer{ID: 10}).Active(ctx); !on || err != nil || d.Stats().Writes != writes {
						t.Errorf("Active after the rollback = %v, %v", on, err)
					}
					return err
				},
			} {
				if err := d.Run(f); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

// Parallel requests for one user agree on an answer, although the function draws lots.
func TestParallelFeatures(t *testing.T) {
	for name, target := range sessionTargets(t) {
		t.Run(name, func(t *testing.T) {
			o, d := dbtest.Isolate(t, shopOptions(target.url, []db.Driver{target.driver}))
			c := origotest.New(t, o)
			if err := d.Run(feature.CreateTable); err != nil {
				t.Fatal(err)
			}
			answers := make([]map[string]any, 16)
			var wg sync.WaitGroup
			for i := range answers {
				wg.Go(func() {
					c.HTTP("GET /features", authtest.ActingAs(t.Context(), &customer{ID: 1})).OK().Decode(&answers[i])
				})
			}
			wg.Wait()
			for _, a := range answers {
				if len(a) != 2 || !maps.Equal(a, answers[0]) {
					t.Errorf("answers %v and %v", answers[0], a)
				}
			}
		})
	}
}

// The answers of this feature differ on each run of its function.
var drawn = feature.Define("drawn", func(context.Context, *customer) (int64, error) { return time.Now().UnixNano(), nil })

func TestFeatureStoreContract(t *testing.T) {
	for name, target := range sessionTargets(t) {
		t.Run(name, func(t *testing.T) {
			o, d := dbtest.Isolate(t, shopOptions(target.url, []db.Driver{target.driver}))
			if _, err := origo.New(o); err != nil {
				t.Fatal(err)
			}
			if err := d.Run(feature.CreateTable); err != nil {
				t.Fatal(err)
			}
			if err := d.Run(func(ctx context.Context) error {
				featuretest.StoreContract(t, func(t *testing.T) feature.Store {
					if _, err := db.Table("features").AllowGlobal().Delete(ctx); err != nil {
						t.Fatal(err)
					}
					return featuresInApp{ctx}
				})
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// featuresInApp is the store of the app with the ctx of a call, where the database module
// lives, in place of the test's.
type featuresInApp struct{ ctx context.Context }

var features feature.DatabaseStore

//nolint:contextcheck // the database module lives in the app ctx
func (s featuresInApp) Get(_ context.Context, names, scopes []string) (map[feature.Pair][]byte, error) {
	return features.Get(s.ctx, names, scopes)
}

//nolint:contextcheck // the database module lives in the app ctx
func (s featuresInApp) Add(_ context.Context, name, scope string, value []byte) ([]byte, error) {
	return features.Add(s.ctx, name, scope, value)
}

//nolint:contextcheck // the database module lives in the app ctx
func (s featuresInApp) Set(_ context.Context, name, scope string, value []byte) error {
	return features.Set(s.ctx, name, scope, value)
}

//nolint:contextcheck // the database module lives in the app ctx
func (s featuresInApp) UpdateAll(_ context.Context, name string, value []byte) error {
	return features.UpdateAll(s.ctx, name, value)
}

//nolint:contextcheck // the database module lives in the app ctx
func (s featuresInApp) Forget(_ context.Context, name, scope string) error {
	return features.Forget(s.ctx, name, scope)
}

//nolint:contextcheck // the database module lives in the app ctx
func (s featuresInApp) Purge(_ context.Context, names ...string) error {
	return features.Purge(s.ctx, names...)
}

//nolint:contextcheck // the database module lives in the app ctx
func (s featuresInApp) Names(_ context.Context) ([]string, error) { return features.Names(s.ctx) }

// The answers stay in the default database on a ctx of a named connection.
func TestFeaturesIgnoreTheNamedConnection(t *testing.T) {
	dir := filepath.ToSlash(t.TempDir())
	o := shopOptions("sqlite://"+dir+"/app.db", []db.Driver{sqlite.Driver})
	o.Env = origo.NewEnv(map[string]string{
		"DATABASE_URL": "sqlite://" + dir + "/app.db", "DATABASE_CONNECTIONS": "reports",
		"DATABASE_REPORTS_URL": "sqlite://" + dir + "/reports.db",
	})
	o, d := dbtest.Isolate(t, o)
	if _, err := origo.New(o); err != nil {
		t.Fatal(err)
	}
	if err := d.Run(func(ctx context.Context) error {
		err := feature.CreateTable(ctx)
		reports := db.Connection(ctx, "reports")
		f := newCheckout.For(&customer{ID: 10})
		_, asked := f.Active(reports)
		return errors.Join(err, asked, f.Deactivate(reports), newCheckout.ForEveryone().Activate(reports), f.Forget(reports), feature.Purge(reports, newCheckout))
	}); err != nil {
		t.Fatal(err)
	}
}

// The test of the documentation.
func TestIsolatedFeatures(t *testing.T) {
	o, flags := featuretest.Isolate(shopOptions(sqlite.Memory, []db.Driver{sqlite.Driver}))
	c := origotest.New(t, o)
	bob := authtest.ActingAs(t.Context(), &customer{ID: 1})
	c.HTTP("POST /checkout", bob).Status(400)
	featuretest.Set(flags, newCheckout, true)
	c.HTTP("POST /checkout", bob).OK()
}
