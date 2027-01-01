package feature_test

import (
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/cli"
	"github.com/go-origo/origo/core"
	db "github.com/go-origo/origo/database"
	"github.com/go-origo/origo/feature"
	"github.com/go-origo/origo/feature/featuretest"
	"github.com/go-origo/origo/mcp"
	origotest "github.com/go-origo/origo/testing"
	"github.com/go-origo/origo/web"
)

type User struct {
	ID   int64
	Beta bool
}

type Team struct {
	Slug string `db:",pk"`
}

func (t Team) FeatureScope() string { return feature.KeyOf("team", t.Slug) }

type Color string

var (
	newCheckout = feature.Define("new-checkout", func(_ context.Context, u *User) (bool, error) {
		return u.Beta || u.ID%10 == 0, nil
	})
	buttonColor = feature.Define("button-color", func(_ context.Context, u *User) (Color, error) {
		if u.Beta {
			return "green", nil
		}
		return "", nil
	})
	banner = feature.Define("banner", func(_ context.Context, u *User) (bool, error) {
		return u == nil, nil
	}).ForGuests()
	anyone      = feature.Define("anyone", func(context.Context, feature.Scope) (bool, error) { return true, nil })
	maintenance = feature.Define("maintenance", func(context.Context, feature.Global) (bool, error) { return false, nil })
	billing     = feature.Define("billing", func(_ context.Context, t Team) (bool, error) { return t.Slug == "big", nil })

	rolled  atomic.Int64
	rollout = feature.Define("rollout", func(context.Context, *User) (bool, error) {
		rolled.Add(1)
		return rand.IntN(2) == 0, nil
	})

	errDecide = errors.New("no connection")
	failing   = feature.Define("failing", func(context.Context, int8Scope) (bool, error) { return true, errDecide })
	steady    = feature.Define("steady", func(context.Context, int8Scope) (bool, error) { return true, nil })
	unsaved   = feature.Define("unsaved", func(context.Context, Team) (bool, error) { return true, nil })

	paused atomic.Bool
	pilot  = feature.Define("pilot", func(context.Context, Team) (bool, error) { return true, nil }).
		Before(func(_ context.Context, t Team) (bool, bool) { return t.Slug == "staff", paused.Load() })
)

type int8Scope int8

func (*int8Scope) FeatureScope() string { return "int8" } // on the pointer

// store counts the reads, and fails when fail is set.
type store struct {
	*feature.MemoryStore
	reads atomic.Int64
	fail  atomic.Pointer[error]
}

func newStore() *store { return &store{MemoryStore: feature.NewMemoryStore()} }

func (s *store) failed() error {
	if err := s.fail.Load(); err != nil {
		return *err
	}
	return nil
}

func (s *store) Get(ctx context.Context, features, scopes []string) (map[feature.Pair][]byte, error) {
	s.reads.Add(1)
	if err := s.failed(); err != nil {
		return nil, err
	}
	return s.MemoryStore.Get(ctx, features, scopes)
}

func (s *store) Add(ctx context.Context, name, scope string, value []byte) ([]byte, error) {
	if err := s.failed(); err != nil {
		return nil, err
	}
	return s.MemoryStore.Add(ctx, name, scope, value)
}

func (s *store) stored(ctx context.Context, t *testing.T, name, scope string) string {
	t.Helper()
	got, err := s.MemoryStore.Get(ctx, []string{name}, []string{scope})
	if err != nil {
		t.Fatal(err)
	}
	return string(got[feature.Pair{Feature: name, Scope: scope}])
}

// app is an app whose command runs a function, which is one call.
type app struct {
	t   testing.TB
	s   *store
	cmd *core.Command[core.NoInput, core.NoOutput]
}

func newApp(t *testing.T) *app {
	t.Helper()
	s := newStore()
	a := newAppOn(t, s)
	a.s = s
	return a
}

// newAppOn returns an app on the store s. Its field s is nil.
func newAppOn(t testing.TB, s feature.Store) *app {
	t.Helper()
	a := &app{t: t}
	_, err := origo.New(origo.Options[core.App]{
		Env: origo.NewEnv(map[string]string{"FEATURE_STORE": "own"}),
		Configure: func(cfg *origo.Config, _ *origo.Env) {
			origo.Section[feature.Config](cfg).Stores = map[string]feature.Store{"own": s}
		},
		Register: func(c *core.App) { a.cmd = c.Command(run) },
	})
	if err != nil {
		t.Fatal(err)
	}
	return a
}

type bodyKey struct{}

func run(ctx context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
	ctx.Value(bodyKey{}).(func(context.Context))(ctx)
	return core.NoOutput{}, nil
}

func (a *app) call(f func(ctx context.Context)) {
	a.t.Helper()
	a.nested(a.t.Context(), f)
}

func (a *app) nested(ctx context.Context, f func(ctx context.Context)) {
	a.t.Helper()
	if _, err := a.cmd.Call(context.WithValue(ctx, bodyKey{}, f), core.NoInput{}); err != nil {
		a.t.Error(err)
	}
}

func active[S, V any](t *testing.T, ctx context.Context, f feature.Flag[S, V], scope S) bool {
	t.Helper()
	on, err := f.For(scope).Active(ctx)
	if err != nil {
		t.Fatal(err)
	}
	return on
}

func must(t testing.TB, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func TestAnswersAreStored(t *testing.T) {
	a := newApp(t)
	user := &User{ID: 10}
	a.call(func(ctx context.Context) {
		if !active(t, ctx, newCheckout, user) || active(t, ctx, newCheckout, &User{ID: 11}) {
			t.Error("the function did not decide the first answer")
		}
		if active(t, ctx, buttonColor, user) {
			t.Error("the zero value is active")
		}
		color, err := buttonColor.For(&User{ID: 3, Beta: true}).Value(ctx)
		if color != "green" || err != nil {
			t.Errorf("Value = %q, %v", color, err)
		}
		if !active(t, ctx, billing, Team{Slug: "big"}) || active(t, ctx, maintenance, feature.Global{}) {
			t.Error("a scope with its own key got the wrong answer")
		}
	})
	for scope, want := range map[feature.Pair]string{
		{Feature: "new-checkout", Scope: "User|10"}:   "true",
		{Feature: "new-checkout", Scope: "User|11"}:   "false",
		{Feature: "button-color", Scope: "User|10"}:   "false",
		{Feature: "button-color", Scope: "User|3"}:    `"green"`,
		{Feature: "billing", Scope: "team|big"}:       "true",
		{Feature: "maintenance", Scope: "__global"}:   "false",
		{Feature: "new-checkout", Scope: "unwritten"}: "",
	} {
		if got := a.s.stored(t.Context(), t, scope.Feature, scope.Scope); got != want {
			t.Errorf("%v is stored as %q, want %q", scope, got, want)
		}
	}
	a.call(func(ctx context.Context) {
		// The function would answer true for this copy.
		if active(t, ctx, newCheckout, &User{ID: 11, Beta: true}) {
			t.Error("the answer changed with the user")
		}
	})
}

func TestARolloutKeepsItsAnswers(t *testing.T) {
	a := newApp(t)
	first := map[int64]bool{}
	on := 0
	before := rolled.Load()
	for range 2 {
		a.call(func(ctx context.Context) {
			for id := int64(1); id <= 1000; id++ {
				got := active(t, ctx, rollout, &User{ID: id})
				if earlier, ok := first[id]; ok && got != earlier {
					t.Fatalf("user %d changed to %v", id, got)
				}
				if first[id] = got; got {
					on++
				}
			}
		})
	}
	if on < 2*400 || on > 2*600 {
		t.Errorf("%d of 1000 users are in a rollout of half", on/2)
	}
	if n := rolled.Load() - before; n != 1000 {
		t.Errorf("the function ran %d times for 1000 users", n)
	}
}

func TestParallelFirstQuestionsAgree(t *testing.T) {
	a := newApp(t)
	answers := make([]bool, 32)
	ask := func(ctx context.Context, i int) { answers[i] = active(t, ctx, rollout, &User{ID: 1}) }
	same := func() {
		t.Helper()
		for i := range answers {
			if answers[i] != answers[0] {
				t.Fatal("parallel questions got different answers")
			}
		}
	}
	var wg sync.WaitGroup
	for i := range answers { // each in a call of its own
		wg.Go(func() { a.call(func(ctx context.Context) { ask(ctx, i) }) })
	}
	wg.Wait()
	same()
	must(t, a.s.Purge(t.Context(), "rollout"))
	a.call(func(ctx context.Context) { // all in one call
		for i := range answers {
			wg.Go(func() { ask(ctx, i) })
		}
		wg.Wait()
	})
	same()
}

func TestOneCallSeesOneAnswer(t *testing.T) {
	a := newApp(t)
	user := &User{ID: 10}
	a.call(func(ctx context.Context) {
		active(t, ctx, newCheckout, user)
		must(t, a.s.Set(ctx, "new-checkout", "User|10", []byte("false"))) // another request
		a.nested(ctx, func(ctx context.Context) {
			if !active(t, ctx, newCheckout, user) {
				t.Error("a nested Call sees another answer")
			}
		})
		if !active(t, ctx, newCheckout, user) || a.s.reads.Load() != 1 {
			t.Errorf("the call read the store %d times", a.s.reads.Load())
		}
	})
	a.call(func(ctx context.Context) {
		if active(t, ctx, newCheckout, user) {
			t.Error("the next call sees the old answer")
		}
	})
}

func TestChanges(t *testing.T) {
	a := newApp(t)
	one, two := &User{ID: 1}, &User{ID: 2}
	a.call(func(ctx context.Context) {
		f := newCheckout.For(one)
		must(t, f.Activate(ctx))
		if !active(t, ctx, newCheckout, one) || a.s.reads.Load() != 1 {
			t.Error("Activate is not seen by the same call")
		}
		must(t, f.Deactivate(ctx))
		if active(t, ctx, newCheckout, one) {
			t.Error("active after Deactivate")
		}
		must(t, f.ActivateWith(ctx, true))
		must(t, f.Forget(ctx))
		if active(t, ctx, newCheckout, one) {
			t.Error("Forget did not make the function decide again")
		}

		must(t, buttonColor.For(one).ActivateWith(ctx, "red"))
		must(t, buttonColor.For(two).Deactivate(ctx))
		must(t, buttonColor.ForEveryone().ActivateWith(ctx, "blue"))
		for _, u := range []*User{one, two} {
			if color, err := buttonColor.For(u).Value(ctx); color != "blue" || err != nil {
				t.Errorf("after ForEveryone Value = %q, %v", color, err)
			}
		}
		if active(t, ctx, buttonColor, &User{ID: 3}) {
			t.Error("ForEveryone changed a user nobody asked about")
		}

		must(t, newCheckout.ForEveryone().Activate(ctx))
		if !active(t, ctx, newCheckout, one) {
			t.Error("inactive after ForEveryone().Activate")
		}
		must(t, newCheckout.ForEveryone().Deactivate(ctx))
		if active(t, ctx, newCheckout, one) {
			t.Error("active after ForEveryone().Deactivate")
		}

		must(t, newCheckout.ForEveryone().Activate(ctx))
		must(t, feature.Purge(ctx))
		if !active(t, ctx, newCheckout, one) {
			t.Error("Purge without flags deleted something")
		}
		must(t, feature.Purge(ctx, newCheckout, billing))
		if active(t, ctx, newCheckout, one) || !active(t, ctx, buttonColor, one) {
			t.Error("Purge deleted the wrong feature")
		}

		for name, err := range map[string]error{
			"Activate of a color":                 buttonColor.For(one).Activate(ctx),
			"Activate of a color for everyone":    buttonColor.ForEveryone().Activate(ctx),
			"ActivateWith zero":                   buttonColor.For(one).ActivateWith(ctx, ""),
			"ActivateWith zero for everyone":      buttonColor.ForEveryone().ActivateWith(ctx, ""),
			"Activate for a guest":                newCheckout.For(nil).Activate(ctx),
			"Forget for a guest":                  newCheckout.For(nil).Forget(ctx),
			"Activate for a user without an ID":   newCheckout.For(&User{}).Activate(ctx),
			"Active for a user without an ID":     errOf(newCheckout.For(&User{}).Active(ctx)),
			"Active for a key without an ID":      errOf(unsaved.For(Team{}).Active(ctx)),
			"a function that fails":               errOf(failing.For(0).Active(ctx)),
			"a value that encodes as an inactive": looksInactive.For(one).ActivateWith(ctx, encodesAsFalse{1}),
		} {
			if err == nil {
				t.Errorf("%s succeeded", name)
			}
		}
		if _, err := failing.For(0).Active(ctx); !errors.Is(err, errDecide) || a.s.stored(ctx, t, "failing", "int8") != "" {
			t.Errorf("a function that fails = %v, and stored %q", err, a.s.stored(ctx, t, "failing", "int8"))
		}
	})
}

func TestOutsideOfAnApp(t *testing.T) {
	user := &User{ID: 1}
	for name, err := range map[string]error{
		"Active":      errOf(newCheckout.For(user).Active(t.Context())),
		"Activate":    newCheckout.For(user).Activate(t.Context()),
		"ForEveryone": newCheckout.ForEveryone().Activate(t.Context()),
		"Purge":       feature.Purge(t.Context(), newCheckout),
		"All":         errOf(feature.All(t.Context(), user)),
	} {
		if err == nil {
			t.Errorf("%s succeeded", name)
		}
	}
}

func errOf[T any](_ T, err error) error { return err }

type encodesAsFalse struct{ N int }

func (encodesAsFalse) MarshalJSON() ([]byte, error) { return []byte("false"), nil }

var looksInactive = feature.Define("looks-inactive", func(context.Context, *User) (encodesAsFalse, error) { return encodesAsFalse{}, nil })

// Pause holds for those who never asked, and keeps the stored answers.
func TestPause(t *testing.T) {
	a := newApp(t)
	staff, one, never := &User{ID: 10}, &User{ID: 1}, &User{ID: 20}
	a.call(func(ctx context.Context) {
		if !active(t, ctx, newCheckout, staff) {
			t.Fatal("inactive before the pause")
		}
		must(t, buttonColor.For(one).ActivateWith(ctx, "red"))
		must(t, newCheckout.Pause(ctx))
		if active(t, ctx, newCheckout, staff) {
			t.Error("active after Pause in the same call")
		}
	})
	a.call(func(ctx context.Context) {
		must(t, newCheckout.For(one).Activate(ctx))
		must(t, newCheckout.ForEveryone().Activate(ctx))
		must(t, feature.Purge(ctx, billing))
		for _, u := range []*User{staff, one, never} {
			if active(t, ctx, newCheckout, u) {
				t.Errorf("active for user %d during the pause", u.ID)
			}
		}
		if got := a.s.stored(ctx, t, "new-checkout", "User|20"); got != "" {
			t.Errorf("a question during the pause stored %q", got)
		}
		all, err := feature.All(ctx, one, newCheckout, buttonColor)
		if want := map[string]any{"new-checkout": false, "button-color": Color("red")}; err != nil || !maps.Equal(all, want) {
			t.Errorf("All = %v, %v, want %v", all, err, want)
		}
		must(t, newCheckout.Resume(ctx))
		for _, u := range []*User{staff, one, never} {
			if !active(t, ctx, newCheckout, u) {
				t.Errorf("inactive for user %d after Resume", u.ID)
			}
		}
		must(t, newCheckout.Resume(ctx))
	})
	if err := newCheckout.Pause(t.Context()); err == nil {
		t.Error("Pause outside of an app succeeded")
	}
}

// A flag whose function fails does not take the others with it.
func TestAllWithAFlagThatFails(t *testing.T) {
	a := newApp(t)
	a.call(func(ctx context.Context) {
		all, err := feature.All(ctx, int8Scope(1), failing, steady)
		if want := map[string]any{"failing": false, "steady": true}; err != nil || !maps.Equal(all, want) {
			t.Errorf("All = %v, %v, want %v", all, err, want)
		}
		if err := feature.Load(ctx, []int8Scope{1}, failing); !errors.Is(err, errDecide) {
			t.Errorf("Load = %v", err)
		}
		if _, err := failing.For(1).Active(ctx); !errors.Is(err, errDecide) {
			t.Errorf("All kept the answer of a function that failed: %v", err)
		}
		// Only the flags of the list, not all those of the type.
		all, err = feature.All(ctx, &User{ID: 10}, newCheckout)
		if err != nil || !maps.Equal(all, map[string]any{"new-checkout": true}) {
			t.Errorf("All of one flag = %v, %v", all, err)
		}
	})
}

func TestGuests(t *testing.T) {
	a := newApp(t)
	a.call(func(ctx context.Context) {
		if active(t, ctx, newCheckout, nil) {
			t.Error("a feature without ForGuests is active for a guest")
		}
		if names, err := a.s.Names(ctx); err != nil || len(names) != 0 {
			t.Errorf("a guest was stored: %v, %v", names, err)
		}
		if !active(t, ctx, banner, nil) || active(t, ctx, banner, &User{ID: 1}) {
			t.Error("ForGuests did not ask the function")
		}
		for name, guest := range map[string]feature.Scope{"nil": nil, "a nil pointer": (*Team)(nil)} {
			if active(t, ctx, anyone, guest) {
				t.Errorf("%s is not a guest", name)
			}
		}
		must(t, banner.For(nil).Deactivate(ctx))
		if active(t, ctx, banner, nil) {
			t.Error("active after Deactivate for guests")
		}
	})
}

func TestBefore(t *testing.T) {
	a := newApp(t)
	t.Cleanup(func() { paused.Store(false) })
	a.call(func(ctx context.Context) {
		staff, customer := Team{Slug: "staff"}, Team{Slug: "customer"}
		if !active(t, ctx, pilot, customer) {
			t.Error("a hook that does not decide changed the answer")
		}
		paused.Store(true)
		if active(t, ctx, pilot, customer) || !active(t, ctx, pilot, staff) {
			t.Error("the hook did not decide")
		}
		if got := a.s.stored(ctx, t, "pilot", "team|customer"); got != "true" {
			t.Errorf("the hook changed the stored answer to %q", got)
		}
	})
}

func TestAnAnswerThatNoLongerFits(t *testing.T) {
	a := newApp(t)
	a.call(func(ctx context.Context) {
		must(t, a.s.Set(ctx, "button-color", "User|1", []byte(`{"was":"a struct"}`)))
		must(t, a.s.Set(ctx, "new-checkout", "User|1", []byte(`"variant"`)))
		if color, err := buttonColor.For(&User{ID: 1, Beta: true}).Value(ctx); color != "green" || err != nil {
			t.Errorf("Value = %q, %v", color, err)
		}
		if got := a.s.stored(ctx, t, "button-color", "User|1"); got != `"green"` {
			t.Errorf("stored %s", got)
		}
		if !active(t, ctx, newCheckout, &User{ID: 1}) {
			t.Error("a variant is not active as a bool")
		}
	})
}

func TestAllAndLoad(t *testing.T) {
	a := newApp(t)
	a.call(func(ctx context.Context) {
		all, err := feature.All(ctx, &User{ID: 7, Beta: true})
		must(t, err)
		_, random := all["rollout"].(bool)
		delete(all, "rollout")
		if want := map[string]any{"new-checkout": true, "button-color": Color("green"), "banner": false, "looks-inactive": false}; !random || !maps.Equal(all, want) {
			t.Errorf("All = %v, want %v", all, want)
		}
		if n := a.s.reads.Load(); n != 1 {
			t.Errorf("All read the store %d times", n)
		}
		all, err = feature.All[*User](ctx, nil)
		must(t, err)
		if all["new-checkout"] != false || all["banner"] != true {
			t.Errorf("All for a guest = %v", all)
		}

		a.s.reads.Store(0)
		teams := []Team{{Slug: "big"}, {Slug: "small"}, {Slug: "big"}}
		must(t, feature.Load(ctx, teams, billing, pilot))
		for _, team := range teams {
			if active(t, ctx, billing, team) != (team.Slug == "big") || !active(t, ctx, pilot, team) {
				t.Errorf("wrong answers for %s", team.Slug)
			}
		}
		must(t, feature.Load(ctx, teams, billing))
		must(t, feature.Load(ctx, teams))
		must(t, feature.Load(ctx, nil, billing))
		if n := a.s.reads.Load(); n != 1 {
			t.Errorf("a loop after Load read the store %d times", n)
		}
	})
}

// A flag for *User is not for the User that ext:"auth" gives a command that requires a login.
func TestAllWithTheOtherType(t *testing.T) {
	a := newApp(t)
	a.call(func(ctx context.Context) {
		for got, want := range map[error]string{
			errOf(feature.All(ctx, User{ID: 1})):        "no feature is for feature_test.User, but new-checkout is for *feature_test.User: pass a pointer",
			errOf(feature.All(ctx, &Team{Slug: "big"})): "no feature is for *feature_test.Team, but billing is for feature_test.Team: pass the value",
		} {
			if got == nil || !strings.Contains(got.Error(), want) {
				t.Errorf("All = %v, want %q", got, want)
			}
		}
		if all, err := feature.All(ctx, "a type without features"); err != nil || len(all) != 0 {
			t.Errorf("All = %v, %v", all, err)
		}
	})
}

func TestTheFlagsOfAnApp(t *testing.T) {
	decide := func(context.Context, *User) (bool, error) { return true, nil }
	type noKey struct{ Name string }
	type named struct {
		ID   int64
		Code string `db:"code,pk"`
	}
	type embedded struct {
		Base struct {
			ID  int64
			Key string `db:",pk"`
		} `db:",embed"`
	}
	for name, tc := range map[string]struct {
		define func()
		want   []string // empty for an app that starts
	}{
		"none": {func() {}, nil},
		"one": {func() {
			feature.Define("a", decide)
			feature.Define("b", func(context.Context, named) (bool, error) { return true, nil })
			feature.Define("c", func(context.Context, *embedded) (bool, error) { return true, nil })
		}, nil},
		"twice": {func() {
			feature.Define("a", decide)
			feature.Define("a", decide)
		}, []string{"two features are named a, at feature_test.go:", "rename one"}},
		"no name":     {func() { feature.Define("", decide) }, []string{"feature_test.go:", "has no name"}},
		"no function": {func() { feature.Define[*User, bool]("a", nil) }, []string{"a at feature_test.go:", "no function"}},
		"no key": {func() {
			feature.Define("a", func(context.Context, *noKey) (bool, error) { return true, nil })
			feature.Define("b", func(context.Context, string) (bool, error) { return true, nil })
		}, []string{"a at feature_test.go:", "b at feature_test.go:", "FeatureScope() string"}},
	} {
		t.Run(name, func(t *testing.T) {
			feature.Without(func() {
				tc.define()
				_, err := origo.New(origo.Options[core.App]{Env: origo.NewEnv(nil)})
				if (err != nil) != (len(tc.want) > 0) {
					t.Fatalf("New = %v", err)
				}
				for _, want := range tc.want {
					if !strings.Contains(err.Error(), want) {
						t.Errorf("New = %v, want %q", err, want)
					}
				}
			})
		})
	}
}

func TestConfiguration(t *testing.T) {
	for name, tc := range map[string]struct {
		store  string
		stores map[string]feature.Store
		want   string
	}{
		"default":   {},
		"memory":    {store: "memory"},
		"database":  {store: "database", want: "FEATURE_STORE is database, but the app has no default database: set DATABASE_URL"},
		"own":       {store: "own", stores: map[string]feature.Store{"own": newStore()}},
		"unknown":   {store: "s3cret", stores: map[string]feature.Store{"own": newStore()}, want: "use one of database, memory, own"},
		"nil store": {stores: map[string]feature.Store{"own": nil}, want: `Config.Stores["own"] is nil`},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := origo.New(origo.Options[core.App]{
				Env: origo.NewEnv(map[string]string{"FEATURE_STORE": tc.store}),
				Configure: func(cfg *origo.Config, _ *origo.Env) {
					origo.Section[feature.Config](cfg).Stores = tc.stores
				},
			})
			switch {
			case tc.want == "" && err != nil:
				t.Error(err)
			case tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), "s3cret")):
				t.Errorf("New = %v, want %q", err, tc.want)
			}
		})
	}
}

type checkoutInput struct {
	UserID int64 `json:"user_id"`
}

func byID(_ context.Context, in checkoutInput) (*User, error) {
	switch in.UserID {
	case 0:
		return nil, nil
	case -1:
		return nil, errors.New("no such user")
	}
	return &User{ID: in.UserID}, nil
}

func options(configure func(*feature.Config)) origo.Options[core.App] {
	return origo.Options[core.App]{
		Env:    origo.NewEnv(nil),
		Config: origo.Config{Channels: []core.Channel{web.New(web.Config{}), cli.New(cli.Config{}), mcp.New(mcp.Config{Path: "/mcp"})}},
		Configure: func(cfg *origo.Config, _ *origo.Env) {
			if configure != nil {
				configure(origo.Section[feature.Config](cfg))
			}
		},
		Register: func(a *core.App) {
			a.With(feature.Require(newCheckout, byID)).HTTP("POST /checkout").CLI("checkout").MCP("checkout").
				Command(func(context.Context, checkoutInput) (core.NoOutput, core.NoErrors) { return core.NoOutput{}, nil })
		},
	}
}

// checkout calls the command on every channel.
func checkout(c *origotest.Client, id int64) map[string]*origotest.Result {
	in := map[string]any{"user_id": id}
	return map[string]*origotest.Result{
		"http": c.HTTP("POST /checkout", origotest.JSON(in)),
		"cli":  c.CLI("checkout", fmt.Sprintf("--user_id=%d", id)),
		"mcp":  c.MCP("checkout", in),
	}
}

func TestRequire(t *testing.T) {
	c := origotest.New(t, options(nil))
	for _, r := range checkout(c, 10) {
		r.OK()
	}
	for _, id := range []int64{0, 11} { // a guest, and a user without the feature
		for _, r := range checkout(c, id) {
			r.Category(core.CategoryInvalid).Code("feature_inactive")
			origotest.ErrorIs[feature.Inactive](t, r)
		}
	}
	c.HTTP("POST /checkout", origotest.JSON(map[string]any{"user_id": 11})).Status(400)
	for _, r := range checkout(c, -1) {
		r.Category(core.CategoryInternal)
	}
}

// The store is found from the configuration of the database, and shown before it loses answers.
func TestTheStoreOfAnApp(t *testing.T) {
	const url = "fake://localhost/app"
	fake := db.Driver{Name: "fake", Schemes: []string{"fake"}, Dialect: db.SQLite, Connect: func(string) (driver.Connector, error) { return nil, nil }}
	for name, tc := range map[string]struct {
		env    map[string]string
		about  string
		deploy string // empty without a warning
	}{
		"default":              {nil, "feature (memory)", "the store is memory, because the app has no default database"},
		"default, database":    {map[string]string{"DATABASE_URL": url}, "feature (database)", ""},
		"database":             {map[string]string{"DATABASE_URL": url, "FEATURE_STORE": "database"}, "feature (database)", ""},
		"memory":               {map[string]string{"DATABASE_URL": url, "FEATURE_STORE": "memory"}, "feature (memory)", "FEATURE_STORE is memory"},
		"own":                  {map[string]string{"FEATURE_STORE": "own"}, "feature (own)", ""},
		"database without one": {map[string]string{"FEATURE_STORE": "database"}, "", "set DATABASE_URL"},
	} {
		t.Run(name, func(t *testing.T) {
			o := origo.Options[core.App]{
				Env: origo.NewEnv(tc.env),
				Configure: func(cfg *origo.Config, _ *origo.Env) {
					origo.Section[feature.Config](cfg).Stores = map[string]feature.Store{"own": newStore()}
					if tc.env["DATABASE_URL"] != "" {
						origo.Section[db.Config](cfg).Drivers = []db.Driver{fake}
					}
				},
			}
			builtin := func(args ...string) (string, int) {
				var out strings.Builder
				_, code := origo.Builtin(o, args, &out, &out)
				return out.String(), code
			}
			if out, code := builtin("about"); !strings.Contains(out, tc.about) || (code == 0) != (tc.about != "") {
				t.Errorf("about = %d, %s", code, out)
			}
			if out, code := builtin("env:check", "--example="); (code == 0) != (tc.about != "") {
				t.Errorf("env:check = %d, %s", code, out)
			}
			out, _ := builtin("deploy:check")
			if !strings.Contains(out, tc.deploy) || strings.Contains(out, "feature:") != (tc.deploy != "") {
				t.Errorf("deploy:check = %s, want %q", out, tc.deploy)
			}
		})
	}
}

func TestAStoreThatFails(t *testing.T) {
	s := newStore()
	cause := errors.New("the server is gone")
	s.fail.Store(&cause)
	c := origotest.New(t, options(func(cfg *feature.Config) {
		cfg.Store, cfg.Stores = "own", map[string]feature.Store{"own": s}
	}))
	for channel, r := range checkout(c, 10) {
		if r.Err == nil || !strings.Contains(r.Err.Error(), "This feature is not available.") || strings.Contains(r.Err.Error(), "gone") {
			t.Errorf("%s: %v", channel, r.Err)
		}
	}
	c.HTTP("POST /checkout", origotest.JSON(map[string]any{"user_id": 10})).Status(503).Code("feature_unavailable")

	a := newApp(t)
	for _, mistake := range []error{db.ErrInvalidQuery, db.ErrTransactionEnded} {
		a.s.fail.Store(&mistake)
		a.call(func(ctx context.Context) {
			if _, err := newCheckout.For(&User{ID: 10}).Active(ctx); !errors.Is(err, mistake) || errors.Is(err, feature.ErrUnavailable) {
				t.Errorf("Active after a mistake = %v", err)
			}
		})
	}
	a.s.fail.Store(&cause)
	a.call(func(ctx context.Context) {
		on, err := newCheckout.For(&User{ID: 10}).Active(ctx)
		if on || !errors.Is(err, feature.ErrUnavailable) || !errors.Is(err, cause) {
			t.Errorf("Active = %v, %v", on, err)
		}
		canceled, cancel := context.WithCancel(ctx)
		cancel()
		if _, err := newCheckout.For(&User{ID: 10}).Active(canceled); err == nil || errors.Is(err, feature.ErrUnavailable) {
			t.Errorf("Active in a canceled call = %v", err)
		}
	})
}

func TestMemoryStore(t *testing.T) {
	featuretest.StoreContract(t, func(*testing.T) feature.Store { return feature.NewMemoryStore() })
}

func TestIsolate(t *testing.T) {
	s := newStore()
	cause := errors.New("the store of the app is used")
	s.fail.Store(&cause)
	o, flags := featuretest.Isolate(options(func(cfg *feature.Config) {
		cfg.Store, cfg.Stores = "own", map[string]feature.Store{"own": s}
	}))
	c := origotest.New(t, o)
	in := func(id int64) origotest.RequestOption { return origotest.JSON(map[string]any{"user_id": id}) }
	c.HTTP("POST /checkout", in(10)).OK()
	c.HTTP("POST /checkout", in(11)).Status(400)
	featuretest.Set(flags, newCheckout, true)
	c.HTTP("POST /checkout", in(11)).OK()
	c.HTTP("POST /checkout", in(0)).OK()
	featuretest.Set(flags, newCheckout, false)
	c.HTTP("POST /checkout", in(10)).Status(400)
}
