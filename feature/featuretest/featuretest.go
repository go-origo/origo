// Package featuretest helps to test apps that use origo/feature, and stores.
//
//	o, flags := featuretest.Isolate(bootstrap.Options())
//	featuretest.Set(flags, features.NewCheckout, true)
//	c := origotest.New(t, o)
//	c.HTTP("POST /checkout", as(user)).OK()
package featuretest

import (
	"slices"
	"strconv"
	"sync"
	"testing"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/feature"
	"github.com/go-origo/origo/feature/internal/seam"
)

// Fake holds the answers that Set decides for one app.
type Fake struct{ answers seam.Fake }

// Isolate gives the app an empty store in memory after its own configuration, so a test needs
// no table. The flags without Set decide as usual.
func Isolate[S any](o origo.Options[S]) (origo.Options[S], *Fake) {
	f := &Fake{}
	configure := o.Configure
	o.Configure = func(cfg *origo.Config, env *origo.Env) {
		if configure != nil {
			configure(cfg, env)
		}
		c := origo.Section[feature.Config](cfg)
		c.Store, c.Stores = feature.Memory, nil
		seam.Use(c, &f.answers)
	}
	return o, f
}

// Set makes value the answer of flag for every scope, whatever is stored and also for guests.
// Call it again to change it during the test.
func Set[S, V any](f *Fake, flag feature.Flag[S, V], value V) { f.answers.Set(flag.Name(), value) }

// StoreContract checks that the stores open returns keep the contract of feature.Store. It
// calls open once for each subtest, for a store without answers.
func StoreContract(t *testing.T, open func(t *testing.T) feature.Store) {
	t.Helper()
	for _, test := range []struct {
		name string
		run  func(t *testing.T, s contract)
	}{
		{"Get", get}, {"Add", add}, {"AddOneWinner", addOneWinner}, {"UpdateAll", updateAll},
		{"Forget", forget}, {"Purge", purge},
	} {
		t.Run(test.name, func(t *testing.T) { test.run(t, contract{t, open(t)}) })
	}
}

type contract struct {
	t *testing.T
	feature.Store
}

func (c contract) set(name, scope, value string) {
	c.t.Helper()
	if err := c.Set(c.t.Context(), name, scope, []byte(value)); err != nil {
		c.t.Fatal(err)
	}
}

// want fails unless the store holds exactly the answers, of the features a and b for the
// scopes 1, 2 and 3.
func (c contract) want(answers map[feature.Pair]string) {
	c.t.Helper()
	got, err := c.Get(c.t.Context(), []string{"a", "b"}, []string{"User|1", "User|2", "User|3"})
	if err != nil {
		c.t.Fatal(err)
	}
	for pair, value := range answers {
		if string(got[pair]) != value {
			c.t.Errorf("Get returned %q for %v, want %q", got[pair], pair, value)
		}
	}
	if len(got) != len(answers) {
		c.t.Errorf("Get returned %d answers, want %d", len(got), len(answers))
	}
}

func (c contract) names(want ...string) {
	c.t.Helper()
	got, err := c.Names(c.t.Context())
	if err != nil {
		c.t.Fatal(err)
	}
	slices.Sort(got)
	if !slices.Equal(got, want) {
		c.t.Errorf("Names = %q, want %q", got, want)
	}
}

func get(t *testing.T, s contract) {
	s.want(nil)
	s.names()
	s.set("a", "User|1", "true")
	s.set("a", "User|2", `{"b": 1,  "a": "è"}`)
	s.set("b", "User|1", "false")
	s.set("b", "Team|1", "true")
	s.set("a", "User|1", `"replaced"`)
	s.want(map[feature.Pair]string{
		{Feature: "a", Scope: "User|1"}: `"replaced"`,
		{Feature: "a", Scope: "User|2"}: `{"b": 1,  "a": "è"}`,
		{Feature: "b", Scope: "User|1"}: "false",
	})
	s.names("a", "b")
	if got, err := s.Get(t.Context(), nil, []string{"User|1"}); err != nil || len(got) != 0 {
		t.Errorf("Get without features = %v, %v", got, err)
	}
	if got, err := s.Get(t.Context(), []string{"a"}, nil); err != nil || len(got) != 0 {
		t.Errorf("Get without scopes = %v, %v", got, err)
	}
}

func add(t *testing.T, s contract) {
	if earlier, err := s.Add(t.Context(), "a", "User|1", []byte("false")); err != nil || earlier != nil {
		t.Fatalf("the first Add = %q, %v, want nil", earlier, err)
	}
	if earlier, err := s.Add(t.Context(), "a", "User|1", []byte("true")); err != nil || string(earlier) != "false" {
		t.Fatalf("the second Add = %q, %v, want the first answer", earlier, err)
	}
	s.want(map[feature.Pair]string{{Feature: "a", Scope: "User|1"}: "false"})
}

func addOneWinner(t *testing.T, s contract) {
	earlier := make([][]byte, 8)
	var wg sync.WaitGroup
	for i := range earlier {
		wg.Go(func() {
			var err error
			if earlier[i], err = s.Add(t.Context(), "a", "User|1", []byte(strconv.Itoa(i))); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	winner := slices.IndexFunc(earlier, func(e []byte) bool { return e == nil })
	if winner < 0 {
		t.Fatal("no Add stored its answer")
	}
	want := strconv.Itoa(winner)
	for i, e := range earlier {
		if i != winner && string(e) != want {
			t.Errorf("Add %d returned %q, but Add %d stored %q", i, e, winner, want)
		}
	}
	s.want(map[feature.Pair]string{{Feature: "a", Scope: "User|1"}: want})
}

func updateAll(t *testing.T, s contract) {
	s.set("a", "User|1", "false")
	s.set("a", "User|2", "true")
	s.set("b", "User|3", "false")
	if err := s.UpdateAll(t.Context(), "a", []byte(`"x"`)); err != nil {
		t.Fatal(err)
	}
	s.want(map[feature.Pair]string{
		{Feature: "a", Scope: "User|1"}: `"x"`,
		{Feature: "a", Scope: "User|2"}: `"x"`,
		{Feature: "b", Scope: "User|3"}: "false",
	})
}

func forget(t *testing.T, s contract) {
	s.set("a", "User|1", "true")
	s.set("a", "User|2", "true")
	for range 2 { // also when there is nothing to forget
		if err := s.Forget(t.Context(), "a", "User|1"); err != nil {
			t.Fatal(err)
		}
	}
	s.want(map[feature.Pair]string{{Feature: "a", Scope: "User|2"}: "true"})
}

func purge(t *testing.T, s contract) {
	s.set("a", "User|1", "true")
	s.set("a", "User|2", "true")
	s.set("b", "User|1", "true")
	if err := s.Purge(t.Context()); err != nil {
		t.Fatal(err)
	}
	s.names("a", "b")
	if err := s.Purge(t.Context(), "a", "unknown"); err != nil {
		t.Fatal(err)
	}
	s.want(map[feature.Pair]string{{Feature: "b", Scope: "User|1"}: "true"})
	s.names("b")
}
