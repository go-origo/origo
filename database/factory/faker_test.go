package factory_test

import (
	"context"
	"strings"
	"testing"

	"github.com/go-origo/origo/database/factory"
)

type person struct {
	Name  string
	Email string
	Rank  int
}

var people = factory.New(func(f *factory.Faker) person {
	return person{Name: f.Name(), Email: f.Unique().Email(), Rank: f.Int(1, 5)}
})

func TestSameSeedSameRecords(t *testing.T) {
	make := func(seed uint64) []person {
		ctx := factory.WithFaker(context.Background(), factory.NewFaker(seed))
		out, err := people.MakeMany(ctx, 20)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	a, b, c := make(1), make(1), make(2)
	for i := range a {
		if a[i] != b[i] {
			t.Fatalf("record %d differs: %+v %+v", i, a[i], b[i])
		}
	}
	if a[0] == c[0] && a[1] == c[1] {
		t.Fatal("different seeds gave the same records")
	}
	emails := map[string]bool{}
	for _, p := range a {
		if emails[p.Email] || !strings.HasSuffix(p.Email, "@example.com") {
			t.Fatalf("email %q repeated or outside example.com", p.Email)
		}
		emails[p.Email] = true
	}
}

func TestStateSequenceAndExhaustion(t *testing.T) {
	ctx := factory.WithFaker(context.Background(), factory.NewFaker(7))
	out, err := people.
		State(func(p *person) { p.Name = "fixed" }).
		Sequence(func(p *person) { p.Rank = 1 }, func(p *person) { p.Rank = 2 }).
		MakeMany(ctx, 4)
	if err != nil {
		t.Fatal(err)
	}
	if out[0].Name != "fixed" || out[0].Rank != 1 || out[1].Rank != 2 || out[2].Rank != 1 {
		t.Fatalf("out = %+v", out)
	}
	tiny := factory.New(func(f *factory.Faker) person { return person{Rank: f.Unique().Int(1, 3)} })
	if _, err := tiny.MakeMany(ctx, 4); err == nil || !strings.Contains(err.Error(), "unique") {
		t.Fatalf("exhaustion: %v", err)
	}
	if _, err := people.Has("x", 1, people).MakeMany(ctx, 1); err == nil {
		t.Fatal("Make accepted Has")
	}
	var zero factory.Factory[person]
	if _, err := zero.Make(ctx); err == nil {
		t.Fatal("zero factory made a record")
	}
}

func TestSeedOfIsStable(t *testing.T) {
	a, b := factory.SeedOf("TestX"), factory.SeedOf("TestX")
	if a != b || a == factory.SeedOf("TestY") {
		t.Fatal("unstable seed")
	}
}

func TestNegativeCounts(t *testing.T) { // B1
	ctx := factory.WithFaker(context.Background(), factory.NewFaker(1))
	if _, err := people.MakeMany(ctx, -1); err == nil {
		t.Fatal("MakeMany(-1) succeeded")
	}
	if _, err := people.CreateMany(ctx, -1); err == nil {
		t.Fatal("CreateMany(-1) succeeded")
	}
	if s := factory.NewFaker(1).Digits(-3); s != "" {
		t.Fatalf("Digits(-3) = %q", s)
	}
}
