package identity

import (
	"context"
	"fmt"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/gowuwu/gowuwu"
	"identity/other"
)

type none = gowuwu.NoInput
type Shop = other.Shop

var errDeny = gowuwu.Forbidden("denied")

func deny(*gowuwu.Call, gowuwu.Next) error { return errDeny }

type cmd = func(*gowuwu.Ctx[none]) (string, error)

type titler interface {
	Title(*gowuwu.Ctx[none]) (string, error)
}

type value struct{ a, b string }

func (v value) Title(*gowuwu.Ctx[none]) (string, error) { return v.a, nil }

type small struct{}

func (small) Title(*gowuwu.Ctx[none]) (string, error) { return "small", nil }

type empty struct{}

func (*empty) Title(*gowuwu.Ctx[none]) (string, error) { return "empty", nil }

type promoted struct{ *Shop } // through a pointer
type inside struct {          // through a value, not at the start
	n int
	Shop
}
type overrides struct{ *Shop }

func (o overrides) Title(*gowuwu.Ctx[none]) (string, error) { return "override", nil }

type box[T any] struct{ v T }

func (b *box[T]) Open(*gowuwu.Ctx[none]) (string, error) { return fmt.Sprintf("%T", b.v), nil }

type emptyBox[T any] struct{}

func (b *emptyBox[T]) Open(*gowuwu.Ctx[none]) (string, error) {
	var v T
	return fmt.Sprintf("%T", v), nil
}

type A struct{}
type B struct{}

func typeName[T any](*gowuwu.Ctx[none]) (string, error) { var v T; return fmt.Sprintf("%T", v), nil }

func say(s string) cmd { return func(*gowuwu.Ctx[none]) (string, error) { return s, nil } }
func fixed() cmd       { return func(*gowuwu.Ctx[none]) (string, error) { return "fixed", nil } }

func openOf[T any](b *box[T]) cmd { return b.Open }
func nameFor[T any]() cmd         { return typeName[T] }

func TestIdentity(t *testing.T) {
	a, b := &Shop{Name: "a"}, &Shop{Name: "b"}
	in := &inside{Shop: Shop{Name: "in"}}
	var i titler = a
	v, pv := value{"v", ""}, &value{"pv", ""}
	ints, strs, boxA, boxB := &box[int]{}, &box[string]{}, &box[*A]{}, &box[*B]{}
	kept, one := v.Title, say("one")
	reflected := reflect.ValueOf(a).MethodByName("Title").Interface().(cmd)
	dir := func(f cmd) cmd { return f }
	const ok = ""
	for _, x := range []struct {
		name      string
		add, call cmd
		want, err string
	}{
		{"the same instance", a.Title, a.Title, "a", ok},
		{"another instance", a.Title, b.Title, "", "this instance of other.(*Shop).Title isn't added"},
		{"nil receivers", (*empty)(nil).Title, (*empty)(nil).Title, "empty", ok},
		{"promoted through a pointer", a.Title, promoted{a}.Title, "a", ok},
		{"promoted, another instance", a.Title, promoted{b}.Title, "", "this instance"},
		{"promoted through a value", in.Title, in.Shop.Title, "in", ok},
		{"a copy of the outer struct", in.Title, (&inside{Shop: in.Shop}).Title, "", "this instance"},
		{"an override", a.Title, overrides{a}.Title, "", "isn't added to this app"},
		{"through an interface", a.Title, i.Title, "", "not through an interface"},
		{"added through an interface", i.Title, i.Title, "", "Go can't tell"},
		{"added through an interface, other", i.Title, titler(b).Title, "", "Go can't tell"},
		{"value receiver", v.Title, v.Title, "", "use a pointer receiver"},
		{"value receiver, from a pointer", pv.Title, pv.Title, "", "use a pointer receiver"},
		{"value receiver without fields", small{}.Title, small{}.Title, "", "use a pointer receiver"},
		{"value receiver, in a variable", kept, kept, "v", ok},
		{"function, other package", other.Top, dir(other.Top), "top", ok},
		{"closures from one factory", say("1"), say("2"), "", "keep the function in a variable"},
		{"the same closure", one, one, "one", ok},
		{"closures without variables", fixed(), fixed(), "fixed", ok},
		{"generic receiver", ints.Open, ints.Open, "int", ok},
		{"generic, another instance", ints.Open, (&box[int]{}).Open, "", "this instance"},
		{"generic, another type", ints.Open, strs.Open, "", "isn't added"},
		{"generic, same shape", boxA.Open, boxB.Open, "", "isn't added"},
		{"generic, empty, same shape", (&emptyBox[*A]{}).Open, (&emptyBox[*B]{}).Open, "", "isn't added"},
		{"made in generic code", openOf(boxA), openOf(boxA), "", "Go can't tell"},
		{"made in generic code, same shape", openOf(boxA), openOf(boxB), "", "Go can't tell"},
		{"added outside generic code", boxA.Open, openOf(boxA), "", "isn't added"},
		{"generic function", typeName[*A], typeName[*A], "*identity.A", ok},
		{"generic function, same shape", typeName[*A], typeName[*B], "", "isn't added"},
		{"generic functions made in generic code", nameFor[*A](), nameFor[*B](), "", "Go can't tell"},
		{"method expression", func(c *gowuwu.Ctx[none]) (string, error) { return (*Shop).Title(a, c) }, a.Title, "", "isn't added"},
		{"made by reflect", reflected, a.Title, "", "isn't added"},
		{"made by reflect, same variable", reflected, reflected, "a", ok},
		{"nil", a.Title, nil, "", "the command is nil"},
	} {
		app := gowuwu.New()
		app.Add(x.add).Name("x")
		if err := app.Build(); err != nil {
			t.Fatal(x.name, err)
		}
		got, err := app.Call(t.Context(), x.call, nil)
		runtime.GC()
		if got != x.want || (x.err == ok) != (err == nil) || err != nil && !strings.Contains(err.Error(), x.err) {
			t.Errorf("%s: %q %v, want %q %q", x.name, got, err, x.want, x.err)
		} else if err != nil {
			t.Logf("%-40s %v", x.name, err)
		} else {
			t.Logf("%-40s runs %q", x.name, got)
		}
	}
}

// The two dangers of the spike, and the same function added twice.
func TestRulesAreNeverBorrowed(t *testing.T) {
	a, b, stranger := &Shop{Name: "a"}, &Shop{Name: "b"}, &Shop{Name: "stranger"}
	app := gowuwu.New()
	pub, admin := app.Group(), app.Group().Wrap(deny)
	pub.Add(a.Title).Name("pub")
	admin.Add(b.Title).Name("admin")
	both, denied := pub.Add(other.Top).Name("top1"), admin.Add(other.Top).Name("top2")
	if err := app.Build(); err != nil {
		t.Fatal(err)
	}
	check := func(name string, g *gowuwu.Group, f cmd, want, wantErr string) {
		t.Helper()
		got, err := g.Call(t.Context(), f, nil)
		t.Logf("%-30s %q %v", name, got, err)
		if got != want || wantErr == "" != (err == nil) || err != nil && !strings.Contains(err.Error(), wantErr) {
			t.Error(name, got, err)
		}
	}
	check("app, a", app, a.Title, "a", "")
	check("app, b has its own rules", app, b.Title, "", "denied")
	check("pub can't run admin's b", pub, b.Title, "", "outside the place")
	check("admin can't run pub's a", admin, a.Title, "", "outside the place")
	check("admin, b", admin, b.Title, "", "denied")
	check("never added", app, stranger.Title, "", "this instance")
	check("added twice", app, other.Top, "", "and their rules may differ")
	check("twice, from a group", pub, other.Top, "top", "")
	check("twice, from the other group", admin, other.Top, "", "denied")
	check("twice, from what Add returned", both, other.Top, "top", "")
	check("twice, from the other Add", denied, other.Top, "", "denied")
	if got, err := other.Call(t.Context(), app, a); got != "a" || err != nil {
		t.Error("from another package:", got, err)
	}
	if _, err := other.CallTop(t.Context(), both); err != nil {
		t.Error(err)
	}
}

// Stack growth, the garbage collector and many goroutines don't change the answer.
func TestIdentityStress(t *testing.T) {
	app := gowuwu.New()
	shops := make([]*Shop, 50)
	for i := range shops {
		shops[i] = &Shop{Name: fmt.Sprint(i)}
		app.Add(shops[i].Title).Name("s" + shops[i].Name)
	}
	if err := app.Build(); err != nil {
		t.Fatal(err)
	}
	var grow func(n int, f func()) int
	grow = func(n int, f func()) int {
		var pad [64]byte
		if n == 0 {
			f()
			return int(pad[0])
		}
		return grow(n-1, f) + int(pad[n%64])
	}
	var wg sync.WaitGroup
	for w := range 8 {
		wg.Go(func() {
			for n := range 200 {
				s := shops[(n+w)%len(shops)]
				grow(n%30*10, func() {
					if got, err := app.Call(context.Background(), s.Title, nil); got != s.Name || err != nil {
						t.Error(got, err)
					}
					local := Shop{Name: "local"}
					if _, err := app.Call(context.Background(), local.Title, nil); err == nil {
						t.Error("a new instance ran")
					}
				})
				if n%50 == 0 {
					runtime.GC()
				}
			}
		})
	}
	wg.Wait()
}
