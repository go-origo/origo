// Package factory builds model records for tests and seeders:
//
//	var User = factory.New(func(f *factory.Faker) models.User {
//		return models.User{Name: f.Name(), Email: f.Unique().Email()}
//	})
//	var Post = factory.New(func(f *factory.Faker) models.Post {
//		return models.Post{Title: f.Sentence(4)}
//	})
//	users, err := User.Has("posts", 3, Post).CreateMany(ctx, 10)
//
// A Factory is immutable: every method returns a new one. Values come from
// the Faker of ctx (WithFaker, which dbtest sets from the test name), so a
// seed gives the same records; without one each call draws a random seed.
//
// Make builds records without writing. Create writes them with model.Create,
// hooks included, parents (For) before the record and children (Has) after
// it, all in one transaction: a failure leaves nothing. InsertMany is the
// fast path, one multi-row INSERT without hooks, refreshed keys or
// relationships.
package factory

import (
	"context"
	"errors"
	"fmt"

	db "github.com/go-origo/origo/database"
	"github.com/go-origo/origo/database/model"
)

// MaxDepth bounds the nesting of For and Has.
const MaxDepth = 8

// Factory makes records of the model T.
type Factory[T any] struct {
	def         func(*Faker) T
	states      []func(*T)
	seq         []func(*T)
	afterMake   []func(*T)
	afterCreate []func(context.Context, *T) error
	parents     []func(ctx context.Context, m *T) error // For: write before
	inMemory    []func(m *T) error                      // Recycle: no write
	children    []func(ctx context.Context, m *T) error // Has: write after
	depth       int
}

// New returns a factory making records with def.
func New[T any](def func(*Faker) T) Factory[T] { return Factory[T]{def: def, depth: 1} }

func (f Factory[T]) clone() Factory[T] {
	f.states = append([]func(*T){}, f.states...)
	f.seq = append([]func(*T){}, f.seq...)
	f.afterMake = append([]func(*T){}, f.afterMake...)
	f.afterCreate = append([]func(context.Context, *T) error{}, f.afterCreate...)
	f.parents = append([]func(context.Context, *T) error{}, f.parents...)
	f.inMemory = append([]func(*T) error{}, f.inMemory...)
	f.children = append([]func(context.Context, *T) error{}, f.children...)
	return f
}

// State changes the records after def.
func (f Factory[T]) State(fn func(*T)) Factory[T] {
	f = f.clone()
	f.states = append(f.states, fn)
	return f
}

// Sequence applies fns in turn to the records of one call: the first
// record gets fns[0], the second fns[1], and so on, cycling.
func (f Factory[T]) Sequence(fns ...func(*T)) Factory[T] {
	f = f.clone()
	f.seq = fns
	return f
}

// AfterMaking runs fn on each record Make or Create builds.
func (f Factory[T]) AfterMaking(fn func(*T)) Factory[T] {
	f = f.clone()
	f.afterMake = append(f.afterMake, fn)
	return f
}

// AfterCreating runs fn on each record Create writes, in its transaction.
func (f Factory[T]) AfterCreating(fn func(context.Context, *T) error) Factory[T] {
	f = f.clone()
	f.afterCreate = append(f.afterCreate, fn)
	return f
}

// For creates one parent with parent for each record and associates it
// through the belongs_to relationship rel.
func (f Factory[T]) For[P any](rel string, parent Factory[P]) Factory[T] {
	f = f.clone()
	f.depth = max(f.depth, parent.depth+1)
	f.parents = append(f.parents, func(ctx context.Context, m *T) error {
		p, err := parent.create(ctx, fakerOf(ctx), 0)
		if err != nil {
			return err
		}
		return model.Associate(m, rel, &p)
	})
	return f
}

// Recycle associates every record with the existing parent through the
// belongs_to relationship rel. It writes nothing, so Make accepts it.
func (f Factory[T]) Recycle[P any](rel string, parent *P) Factory[T] {
	f = f.clone()
	f.inMemory = append(f.inMemory, func(m *T) error { return model.Associate(m, rel, parent) })
	return f
}

// Has creates n children with child for each record, through the has_one,
// has_many or belongs_to_many relationship rel.
func (f Factory[T]) Has[C any](rel string, n int, child Factory[C]) Factory[T] {
	f = f.clone()
	f.depth = max(f.depth, child.depth+1)
	f.children = append(f.children, func(ctx context.Context, m *T) error {
		if n < 0 {
			return fmt.Errorf("factory: Has(%q) with a negative count", rel)
		}
		faker := fakerOf(ctx)
		for i := range n {
			c, err := child.make(faker, i)
			if err != nil {
				return err
			}
			// CreateRelated sets the key, or attaches through the pivot.
			if err := child.createWith(ctx, &c, func(ctx context.Context, c *C) error {
				return model.CreateRelated(ctx, m, rel, c)
			}); err != nil {
				return err
			}
		}
		return nil
	})
	return f
}

// make builds the i-th record of a call.
func (f Factory[T]) make(faker *Faker, i int) (T, error) {
	var zero T
	if f.def == nil {
		return zero, errors.New("factory: made by a zero Factory; use factory.New")
	}
	m := f.def(faker)
	for _, s := range f.states {
		s(&m)
	}
	if len(f.seq) > 0 {
		f.seq[i%len(f.seq)](&m)
	}
	for _, r := range f.inMemory {
		if err := r(&m); err != nil {
			return zero, err
		}
	}
	if err := faker.Err(); err != nil {
		return zero, err
	}
	for _, a := range f.afterMake {
		a(&m)
	}
	return m, nil
}

// Make builds one record without writing it.
func (f Factory[T]) Make(ctx context.Context) (T, error) {
	out, err := f.MakeMany(ctx, 1)
	if err != nil {
		var zero T
		return zero, err
	}
	return out[0], nil
}

var errNegative = errors.New("factory: negative record count")

// MakeMany builds n records without writing them. It fails on For and Has,
// which need writes.
func (f Factory[T]) MakeMany(ctx context.Context, n int) ([]T, error) {
	if len(f.parents) > 0 || len(f.children) > 0 {
		return nil, errors.New("factory: For and Has create records; use Create, or Recycle an existing parent")
	}
	if n < 0 {
		return nil, errNegative
	}
	faker := fakerOf(ctx)
	out := make([]T, 0, n)
	for i := range n {
		m, err := f.make(faker, i)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, nil
}

// create makes and writes the i-th record.
func (f Factory[T]) create(ctx context.Context, faker *Faker, i int) (T, error) {
	m, err := f.make(faker, i)
	if err != nil {
		return m, err
	}
	err = f.createWith(ctx, &m, model.Create[T])
	return m, err
}

// createWith writes the made record *m with write, between its parents and
// its children.
func (f Factory[T]) createWith(ctx context.Context, m *T, write func(context.Context, *T) error) error {
	if f.depth > MaxDepth {
		return fmt.Errorf("factory: For and Has nest deeper than %d", MaxDepth)
	}
	for _, p := range f.parents {
		if err := p(ctx, m); err != nil {
			return err
		}
	}
	if err := write(ctx, m); err != nil {
		return err
	}
	for _, c := range f.children {
		if err := c(ctx, m); err != nil {
			return err
		}
	}
	for _, a := range f.afterCreate {
		if err := a(ctx, m); err != nil {
			return err
		}
	}
	return nil
}

// Create builds and writes one record.
func (f Factory[T]) Create(ctx context.Context) (T, error) {
	out, err := f.CreateMany(ctx, 1)
	if err != nil {
		var zero T
		return zero, err
	}
	return out[0], nil
}

// CreateMany builds and writes n records with their parents and children,
// in one transaction.
func (f Factory[T]) CreateMany(ctx context.Context, n int) ([]T, error) {
	if f.depth > MaxDepth {
		return nil, fmt.Errorf("factory: For and Has nest deeper than %d", MaxDepth)
	}
	if n < 0 {
		return nil, errNegative
	}
	faker := fakerOf(ctx)
	ctx = WithFaker(ctx, faker)
	out := make([]T, 0, n)
	err := db.Transaction(ctx, func(ctx context.Context) error {
		out = out[:0]
		for i := range n {
			m, err := f.create(ctx, faker, i)
			if err != nil {
				return err
			}
			out = append(out, m)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// InsertMany builds n records and inserts them with model.InsertMany: no
// hooks, no refreshed keys, no relationships. It fails on For, Has and
// AfterCreating.
func (f Factory[T]) InsertMany(ctx context.Context, n int) error {
	if len(f.afterCreate) > 0 {
		return errors.New("factory: InsertMany runs no AfterCreating; use CreateMany")
	}
	ms, err := f.MakeMany(ctx, n)
	if err != nil {
		return err
	}
	return model.InsertMany(ctx, ms)
}
