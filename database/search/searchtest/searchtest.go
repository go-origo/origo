// Package searchtest tests what an app indexes and searches, on an engine in
// memory, and checks engines with Run.
package searchtest

import (
	"cmp"
	"context"
	"encoding"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/database/search"
)

// Fake is a search.Engine in memory. It keeps an index, as Meilisearch does, and
// matches as the database engine does: a text field contains the terms, a prefix
// field starts with them, ignoring case, and the newest key comes first.
type Fake struct {
	mu      sync.Mutex
	indexes map[string]*contents
}

type contents struct {
	index *search.Index
	docs  map[string]search.Document
}

var _ search.Engine = (*Fake)(nil)

// New returns an empty Fake for search.Config.Engine.
func New() *Fake { return &Fake{indexes: map[string]*contents{}} }

// Isolate makes the app of o search in a new Fake, whatever SEARCH_DRIVER says:
//
//	opts, d := dbtest.Isolate(t, bootstrap.Options())
//	opts, found := searchtest.Isolate(opts)
//	c := origotest.New(t, opts)
//
// It starts empty: rows that a bulk write inserted need search.Sync.
func Isolate[S any](o origo.Options[S]) (origo.Options[S], *Fake) {
	f := New()
	configure := o.Configure
	o.Configure = func(cfg *origo.Config, env *origo.Env) {
		if configure != nil {
			configure(cfg, env)
		}
		origo.Section[search.Config](cfg).Engine = f
	}
	return o, f
}

// AssertIndexed fails the test unless the index of the model T holds the rows with
// keys:
//
//	searchtest.AssertIndexed[models.Post](t, found, post.ID)
func AssertIndexed[T any](t testing.TB, f *Fake, keys ...any) {
	t.Helper()
	for _, key := range keys {
		if !f.holds(reflect.TypeFor[T](), key) {
			t.Errorf("%s %v is not in the search index", reflect.TypeFor[T](), key)
		}
	}
}

// AssertNotIndexed fails the test if the index of the model T holds one of the
// rows with keys. It passes for a T that has no index, also when T is missing from
// search.Config.Models.
func AssertNotIndexed[T any](t testing.TB, f *Fake, keys ...any) {
	t.Helper()
	for _, key := range keys {
		if f.holds(reflect.TypeFor[T](), key) {
			t.Errorf("%s %v is in the search index", reflect.TypeFor[T](), key)
		}
	}
}

func (f *Fake) holds(model reflect.Type, key any) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, c := range f.indexes {
		if c.index.Model == model {
			_, ok := c.docs[text(key)]
			return ok
		}
	}
	return false
}

func text(key any) string {
	if m, ok := key.(encoding.TextMarshaler); ok {
		if b, err := m.MarshalText(); err == nil {
			return string(b)
		}
	}
	return fmt.Sprint(key)
}

// of returns the contents of index, which it creates. f.mu is held.
func (f *Fake) of(index *search.Index) *contents {
	c, ok := f.indexes[index.Name]
	if !ok {
		c = &contents{docs: map[string]search.Document{}}
		f.indexes[index.Name] = c
	}
	c.index = index
	return c
}

// Upsert stores documents.
func (f *Fake) Upsert(ctx context.Context, index *search.Index, documents []search.Document) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	c := f.of(index)
	for _, d := range documents {
		c.docs[text(d.Key)] = search.Document{Key: d.Key, Values: maps.Clone(d.Values)}
	}
	return nil
}

// Delete removes the documents with keys.
func (f *Fake) Delete(ctx context.Context, index *search.Index, keys []any) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if c, ok := f.indexes[index.Name]; ok {
		for _, key := range keys {
			delete(c.docs, text(key))
		}
	}
	return nil
}

// Flush removes every document.
func (f *Fake) Flush(ctx context.Context, index *search.Index) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if c, ok := f.indexes[index.Name]; ok {
		clear(c.docs)
	}
	return nil
}

// SyncIndex creates the index.
func (f *Fake) SyncIndex(ctx context.Context, index *search.Index) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.of(index)
	return nil
}

// DeleteIndex deletes the index called name.
func (f *Fake) DeleteIndex(ctx context.Context, name string) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	_, ok := f.indexes[name]
	delete(f.indexes, name)
	return ok, nil
}

// Search returns the documents that match request.
func (f *Fake) Search(ctx context.Context, index *search.Index, request search.Request) (search.Hits, error) {
	if err := ctx.Err(); err != nil {
		return search.Hits{}, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	c, ok := f.indexes[index.Name]
	if !ok {
		return search.Hits{}, nil
	}
	var found []search.Document
	for _, d := range c.docs {
		if matches(index, d, request) {
			found = append(found, d)
		}
	}
	orders := append(slices.Clip(request.Orders), search.Order{Column: index.Key.Column, Desc: true})
	slices.SortFunc(found, func(a, b search.Document) int {
		for _, o := range orders {
			n, _ := compare(a.Values[o.Column], b.Values[o.Column])
			if o.Desc {
				n = -n
			}
			if n != 0 {
				return n
			}
		}
		return 0
	})
	hits := search.Hits{Total: int64(len(found))}
	found = found[min(request.Offset, len(found)):]
	for _, d := range found[:min(request.Limit, len(found))] {
		hits.Keys = append(hits.Keys, text(d.Key))
	}
	return hits, nil
}

func matches(index *search.Index, d search.Document, request search.Request) bool {
	for _, f := range request.Filters {
		if !passes(d.Values[f.Column], f) {
			return false
		}
	}
	terms := strings.ToLower(request.Terms)
	return terms == "" || slices.ContainsFunc(index.Text(), func(f search.Field) bool {
		s, _ := d.Values[f.Column].(string)
		if f.Match == search.Prefix {
			return strings.HasPrefix(strings.ToLower(s), terms)
		}
		return strings.Contains(strings.ToLower(s), terms)
	})
}

func passes(v any, f search.Filter) bool {
	equal := func(w any) bool { n, ok := compare(v, w); return ok && n == 0 }
	n, ok := compare(v, f.Value)
	switch f.Op {
	case search.Equal:
		return ok && n == 0
	case search.NotEqual:
		return (v != nil) && (!ok || n != 0)
	case search.Less:
		return ok && n < 0
	case search.LessOrEqual:
		return ok && n <= 0
	case search.Greater:
		return ok && n > 0
	case search.GreaterOrEqual:
		return ok && n >= 0
	case search.In:
		return slices.ContainsFunc(f.Values, equal)
	case search.NotIn:
		return v != nil && !slices.ContainsFunc(f.Values, equal)
	}
	return false
}

// compare orders two values of documents, nil first, and reports whether they are
// of one kind.
func compare(a, b any) (int, bool) {
	if a == nil || b == nil {
		return cmp.Compare(btoi(a != nil), btoi(b != nil)), a == nil && b == nil
	}
	switch x := a.(type) {
	case string:
		y, ok := b.(string)
		return cmp.Compare(x, y), ok
	case bool:
		y, ok := b.(bool)
		return cmp.Compare(btoi(x), btoi(y)), ok
	case int64:
		if y, ok := b.(int64); ok {
			return cmp.Compare(x, y), true
		}
	case uint64:
		if y, ok := b.(uint64); ok {
			return cmp.Compare(x, y), true
		}
	}
	x, xerr := strconv.ParseFloat(fmt.Sprint(a), 64)
	y, yerr := strconv.ParseFloat(fmt.Sprint(b), 64)
	return cmp.Compare(x, y), xerr == nil && yerr == nil
}

func btoi(b bool) int {
	if b {
		return 1
	}
	return 0
}
