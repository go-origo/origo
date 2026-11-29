package identity

import (
	"fmt"
	"testing"

	"github.com/gowuwu/gowuwu"
	"identity/other"
)

type crud[T any] struct{ name string }

func (c *crud[T]) List(*gowuwu.Ctx[none]) (string, error) {
	var v T
	return fmt.Sprintf("%s %T", c.name, v), nil
}

type users struct{ *crud[A] }
type teams struct{ crud[B] }
type deep struct{ *users }

type namedFunc func(*gowuwu.Ctx[none]) (string, error)

func (f namedFunc) Run(c *gowuwu.Ctx[none]) (string, error) { return f(c) }

type ptrTo struct{ p *Shop }

func (v ptrTo) Title(*gowuwu.Ctx[none]) (string, error) { return v.p.Name, nil } // value receiver with one pointer

type arr [1]*Shop

func (v arr) Title(*gowuwu.Ctx[none]) (string, error) { return v[0].Name, nil }

type emb struct{ titler }
type Rules struct{} // empty

func (*Rules) Do(*gowuwu.Ctx[none]) (string, error) { return "did", nil }

func generic[T interface {
	*Shop
	Title(*gowuwu.Ctx[none]) (string, error)
}](t T) cmd {
	return t.Title
}

func TestSkIdentity(t *testing.T) {
	a, b := &Shop{Name: "a"}, &Shop{Name: "b"}
	u1, u2 := users{&crud[A]{"u1"}}, users{&crud[A]{"u2"}}
	t1 := &teams{crud[B]{"t1"}}
	d := deep{&u1}
	f1, f2 := namedFunc(say("f1")), namedFunc(say("f2"))
	for _, x := range []struct {
		name      string
		add, call cmd
	}{
		{"generic CRUD, promoted", u1.List, u1.List},
		{"generic CRUD, promoted, other instance", u1.List, u2.List},
		{"generic CRUD through a value", t1.List, t1.List},
		{"generic CRUD, two levels", d.List, u1.List},
		{"named func type", f1.Run, f1.Run},
		{"named func type, other", f1.Run, f2.Run},
		{"value receiver of one pointer, other", ptrTo{a}.Title, ptrTo{b}.Title},
		{"array receiver of one pointer, other", arr{a}.Title, arr{b}.Title},
		{"embedded interface, other", emb{a}.Title, emb{b}.Title},
		{"embedded interface, ptr, other", (&emb{a}).Title, (&emb{b}).Title},
		{"type parameter", generic(a), generic(a)},
		{"type parameter, other", generic(a), generic(b)},
		{"type parameter, added direct", a.Title, generic(b)},
	} {
		app := gowuwu.New()
		app.Add(x.add).Name("x")
		if err := app.Build(); err != nil {
			t.Fatal(x.name, err)
		}
		got, err := app.Call(t.Context(), x.call, nil)
		t.Logf("%-42s %q %v", x.name, got, err)
	}
	// names
	app := gowuwu.New()
	app.Add(u1.List)
	app.Add(t1.List).Name("teams")
	t.Log("names:", app.Build(), app.Commands()[0].Name)

	// empty receivers in two groups
	app = gowuwu.New()
	pub, admin := app.Group(), app.Group().Wrap(deny)
	r1, r2 := &Rules{}, &Rules{}
	pub.Add(r1.Do).Name("pub")
	admin.Add(r2.Do).Name("admin")
	_ = app.Build()
	for name, g := range map[string]*gowuwu.Group{"app": app, "pub": pub, "admin": admin} {
		got, err := g.Call(t.Context(), r2.Do, nil)
		t.Logf("empty receivers, admin's one from %s: %q %v", name, got, err)
	}

	// a shared function in two apps: each one has its own rules
	one, two := gowuwu.New(), gowuwu.New().Wrap(deny)
	one.Add(other.Top)
	two.Add(other.Top)
	_, _ = one.Build(), two.Build()
	_, e1 := one.Call(t.Context(), other.Top, nil)
	_, e2 := two.Call(t.Context(), other.Top, nil)
	if e1 != nil || e2 != errDeny {
		t.Error(e1, e2)
	}
}
