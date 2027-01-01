package feature_test

import (
	"context"
	"maps"
	"slices"
	"strconv"
	"sync"
	"testing"

	"github.com/go-origo/origo/feature"
)

// The stores of the package have a read of their own, which answers as Store.Get does.
func TestPausedFlagsForManyScopes(t *testing.T) {
	for name, s := range map[string]feature.Store{"memory": feature.NewMemoryStore(), "own": newStore()} {
		t.Run(name, func(t *testing.T) {
			a := newAppOn(t, s)
			users := []*User{{ID: 10}, {ID: 20}, {ID: 31}}
			colors := []Color{"blue", "red", ""}
			a.call(func(ctx context.Context) {
				must(t, buttonColor.For(users[0]).ActivateWith(ctx, colors[0]))
				must(t, buttonColor.For(users[1]).ActivateWith(ctx, colors[1]))
				must(t, newCheckout.For(users[0]).Activate(ctx))
				must(t, newCheckout.Pause(ctx))
			})
			check := func(checkout ...bool) {
				t.Helper()
				a.call(func(ctx context.Context) {
					must(t, feature.Load(ctx, users, newCheckout, buttonColor))
					for i, u := range users {
						color, err := buttonColor.For(u).Value(ctx)
						must(t, err)
						if on := active(t, ctx, newCheckout, u); on != checkout[i] || color != colors[i] {
							t.Errorf("user %d has %v and %q, want %v and %q", u.ID, on, color, checkout[i], colors[i])
						}
					}
				})
				a.call(func(ctx context.Context) {
					all, err := feature.All(ctx, users[0], newCheckout, buttonColor, banner)
					must(t, err)
					if want := map[string]any{"new-checkout": checkout[0], "button-color": colors[0], "banner": false}; !maps.Equal(all, want) {
						t.Errorf("All = %v, want %v", all, want)
					}
				})
			}
			check(false, false, false)
			a.call(func(ctx context.Context) { must(t, newCheckout.Resume(ctx)) })
			check(true, true, false)
		})
	}
}

func TestMemoryStoreKeepsItsValues(t *testing.T) {
	ctx := t.Context()
	var s feature.MemoryStore // the zero value works too
	a := feature.Pair{Feature: "a", Scope: "User|1"}
	check := func(want string) {
		t.Helper()
		got, err := s.Get(ctx, []string{a.Feature}, []string{a.Scope})
		must(t, err)
		if string(got[a]) != want {
			t.Errorf("the store holds %q, want %q", got[a], want)
		}
		got[a][0] = 'X'
	}
	value := []byte("1")
	must(t, s.Set(ctx, a.Feature, a.Scope, value))
	value[0] = 'X'
	check("1")
	check("1") // the first one changed what Get returned
	value = []byte("2")
	must(t, s.UpdateAll(ctx, a.Feature, value))
	value[0] = 'X'
	check("2")
}

func TestMemoryStoreNames(t *testing.T) {
	ctx := t.Context()
	s := feature.NewMemoryStore()
	check := func(want ...string) {
		t.Helper()
		names, err := s.Names(ctx)
		must(t, err)
		slices.Sort(names)
		if !slices.Equal(names, want) {
			t.Errorf("Names = %q, want %q", names, want)
		}
	}
	for _, p := range []feature.Pair{{Feature: "a", Scope: "User|1"}, {Feature: "a", Scope: "User|2"}, {Feature: "b", Scope: "User|1"}} {
		must(t, s.Set(ctx, p.Feature, p.Scope, []byte("true")))
	}
	must(t, s.Forget(ctx, "a", "User|1"))
	check("a", "b")
	must(t, s.Forget(ctx, "a", "User|2")) // the last one
	check("b")
	must(t, s.Forget(ctx, "a", "User|2"))
	must(t, s.UpdateAll(ctx, "a", []byte("true")))
	check("b")
	must(t, s.Purge(ctx, "b", "missing"))
	check()
}

// The race detector checks the locks, also of the read of All and Load.
func TestMemoryStoreConcurrently(t *testing.T) {
	s := feature.NewMemoryStore()
	a := newAppOn(t, s)
	flags := []string{"new-checkout", "button-color"}
	scopes := []string{"User|1", "User|2", "User|3"}
	users := []*User{{ID: 1}, {ID: 2}, {ID: 3}}
	var wg sync.WaitGroup
	for g := range 8 {
		wg.Go(func() {
			for i := range 200 {
				ctx, flag, scope := t.Context(), flags[(g+i)%2], scopes[i%3]
				var err error
				switch (g + i) % 8 {
				case 0:
					_, err = s.Get(ctx, flags, scopes)
				case 1:
					err = s.Set(ctx, flag, scope, []byte(strconv.Itoa(i)))
				case 2:
					_, err = s.Add(ctx, flag, scope, []byte("true"))
				case 3:
					err = s.UpdateAll(ctx, flag, []byte("false"))
				case 4:
					err = s.Forget(ctx, flag, scope)
				case 5:
					err = s.Purge(ctx, flag)
				case 6:
					_, err = s.Names(ctx)
				case 7:
					a.call(func(ctx context.Context) { err = feature.Load(ctx, users, newCheckout, buttonColor) })
				}
				if err != nil {
					t.Error(err)
				}
			}
		})
	}
	wg.Wait()
}
