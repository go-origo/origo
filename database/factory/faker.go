package factory

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"fmt"
	mrand "math/rand/v2"
	"strconv"
	"strings"
	"time"
)

// Faker generates deterministic fake values from its seed. It is not safe
// for concurrent use: give each test or seed run its own.
type Faker struct {
	rng    *mrand.Rand
	seen   map[string]map[string]bool
	unique bool
	parent *Faker
	err    error
}

// maxUniqueTries bounds the attempts Unique makes to find an unseen value.
const maxUniqueTries = 1000

// NewFaker returns a Faker whose sequence depends only on seed.
func NewFaker(seed uint64) *Faker {
	// Fake data needs reproducibility, not unpredictability.
	return &Faker{rng: mrand.New( //nolint:gosec // G404: deterministic by design
		mrand.NewPCG(seed, seed^0x9e3779b97f4a7c15))}
}

// SeedOf hashes name, such as a test name, to a stable seed (FNV-1a).
func SeedOf(name string) uint64 {
	h := uint64(14695981039346656037)
	for i := range len(name) {
		h ^= uint64(name[i])
		h *= 1099511628211
	}
	return h
}

type fakerKey struct{}

// WithFaker gives the factories run with ctx the faker f, so that a test or
// seed run gets one sequence and one uniqueness state.
func WithFaker(ctx context.Context, f *Faker) context.Context {
	return context.WithValue(ctx, fakerKey{}, f)
}

// fakerOf returns the faker of ctx, or a randomly seeded one.
func fakerOf(ctx context.Context) *Faker {
	if f, _ := ctx.Value(fakerKey{}).(*Faker); f != nil {
		return f
	}
	var b [8]byte
	_, _ = rand.Read(b[:])
	return NewFaker(binary.LittleEndian.Uint64(b[:]))
}

func (f *Faker) root() *Faker {
	if f.parent != nil {
		return f.parent
	}
	return f
}

// Unique returns a view of f whose next values were never returned by a
// Unique view of f for the same generator. It gives up after a bounded
// number of tries; the factory then fails with the error.
func (f *Faker) Unique() *Faker {
	r := f.root()
	return &Faker{rng: r.rng, unique: true, parent: r}
}

// Err reports a uniqueness exhaustion.
func (f *Faker) Err() error { return f.root().err }

// gen returns next(), retried until unseen when f is a Unique view.
func (f *Faker) gen(kind string, next func() string) string {
	v := next()
	if !f.unique {
		return v
	}
	r := f.root()
	if r.seen == nil {
		r.seen = map[string]map[string]bool{}
	}
	set := r.seen[kind]
	if set == nil {
		set = map[string]bool{}
		r.seen[kind] = set
	}
	for range maxUniqueTries {
		if !set[v] {
			set[v] = true
			return v
		}
		v = next()
	}
	if r.err == nil {
		r.err = fmt.Errorf("factory: no unique %s after %d tries", kind, maxUniqueTries)
	}
	return v
}

// Int returns an integer in [lo, hi].
func (f *Faker) Int(lo, hi int) int {
	if hi < lo {
		lo, hi = hi, lo
	}
	n := func() int { return lo + f.rng.IntN(hi-lo+1) }
	if !f.unique {
		return n()
	}
	v, _ := strconv.Atoi(f.gen("int:"+strconv.Itoa(lo)+":"+strconv.Itoa(hi), func() string { return strconv.Itoa(n()) }))
	return v
}

// Bool returns true or false.
func (f *Faker) Bool() bool { return f.rng.IntN(2) == 1 }

// Float returns a number in [lo, hi).
func (f *Faker) Float(lo, hi float64) float64 { return lo + f.rng.Float64()*(hi-lo) }

// Digits returns n decimal digits, none for n below 1.
func (f *Faker) Digits(n int) string {
	n = max(n, 0)
	return f.gen("digits"+strconv.Itoa(n), func() string {
		b := make([]byte, n)
		for i := range b {
			b[i] = "0123456789"[f.rng.IntN(10)]
		}
		return string(b)
	})
}

var (
	words = strings.Fields(`alpha amber anchor apple arrow aspen atlas autumn badge basil beacon birch
		bloom breeze brook cable cedar chalk cinder clover comet coral crane crystal dawn delta dune
		ember falcon fern field flint forest frost garnet glade granite harbor hazel heron horizon
		island ivory jasper juniper lagoon lantern laurel lilac lotus maple marble meadow mesa
		meteor mist moss nectar nova oak ocean olive onyx orchid pebble pine plume prairie quartz
		raven reef ridge river robin saffron sage shadow sierra slate spruce stone summit thistle
		thunder timber topaz tundra valley velvet willow winter zephyr`)
	firstNames = strings.Fields(`Ada Alan Alice Amara Ana Ari Ben Bea Carla Chen Dana Dev Elena Emil Eva
		Farah Felix Gia Hana Hugo Ida Ines Ivan Jada Jon Kai Kim Lara Leo Lina Luca Maya Mia Nadia
		Noah Omar Ona Paula Priya Quinn Rafa Rosa Sam Sara Tariq Tess Uma Vera Wen Yara Zoe`)
	lastNames = strings.Fields(`Abe Baker Bianchi Costa Diaz Ekwueme Fischer Garcia Haddad Ito Jensen
		Kowalski Lopez Moreau Nakamura Novak Okafor Park Quispe Rossi Silva Tanaka Urban Varga
		Weber Xu Yilmaz Zhang`)
)

func (f *Faker) pick(list []string) string { return list[f.rng.IntN(len(list))] }

// Word returns a lowercase word.
func (f *Faker) Word() string { return f.gen("word", func() string { return f.pick(words) }) }

// Sentence returns n words, capitalized, with a full stop.
func (f *Faker) Sentence(n int) string {
	return f.gen("sentence", func() string {
		ws := make([]string, max(n, 1))
		for i := range ws {
			ws[i] = f.pick(words)
		}
		s := strings.Join(ws, " ")
		return strings.ToUpper(s[:1]) + s[1:] + "."
	})
}

// FirstName returns a given name.
func (f *Faker) FirstName() string {
	return f.gen("first", func() string { return f.pick(firstNames) })
}

// LastName returns a family name.
func (f *Faker) LastName() string { return f.gen("last", func() string { return f.pick(lastNames) }) }

// Name returns a full name.
func (f *Faker) Name() string {
	return f.gen("name", func() string { return f.pick(firstNames) + " " + f.pick(lastNames) })
}

// Email returns an address at example.com, a reserved domain.
func (f *Faker) Email() string {
	return f.gen("email", func() string {
		return strings.ToLower(f.pick(firstNames)) + "." + strings.ToLower(f.pick(lastNames)) +
			strconv.Itoa(f.rng.IntN(1000)) + "@example.com"
	})
}

// Time returns a UTC time in [from, to), truncated to microseconds as
// PostgreSQL stores it.
func (f *Faker) Time(from, to time.Time) time.Time {
	span := to.Sub(from)
	if span <= 0 {
		return from.UTC().Truncate(time.Microsecond)
	}
	return from.Add(time.Duration(f.rng.Int64N(int64(span)))).UTC().Truncate(time.Microsecond)
}
