package searchtest

import (
	"context"
	"crypto/rand"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/go-origo/origo/database/search"
)

type article struct{}

// articles returns an index with a name of its own, for a server that tests
// share.
func articles() *search.Index {
	return &search.Index{
		Name:  "origo_test_" + strings.ToLower(rand.Text()),
		Model: reflect.TypeFor[article](),
		Key:   search.Field{Column: "id", Weight: 1, Filter: true, Sort: true},
		Fields: []search.Field{
			{Column: "title", Match: search.Contains, Weight: 3, Filter: true},
			{Column: "sku", Match: search.Prefix, Weight: 1},
			{Column: "author_id", Weight: 1, Filter: true, Sort: true},
			{Column: "score", Weight: 1, Filter: true, Sort: true},
			{Column: "hidden", Weight: 1, Filter: true},
		},
	}
}

func doc(id int64, title, sku string, author any, score float64, hidden bool) search.Document {
	return search.Document{Key: id, Values: map[string]any{
		"id": id, "title": title, "sku": sku, "author_id": author, "score": score, "hidden": hidden,
	}}
}

// Run checks that an engine that keeps an index does what search.Engine says. open
// returns the engine, which each subtest calls. The indexes of Run have random
// names and are deleted.
func Run(t *testing.T, open func(t testing.TB) search.Engine) {
	setup := func(t *testing.T) (context.Context, search.Engine, *search.Index) {
		ctx := search.WithWait(t.Context())
		e, index := open(t), articles()
		if err := e.SyncIndex(ctx, index); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if _, err := e.DeleteIndex(context.WithoutCancel(ctx), index.Name); err != nil {
				t.Error(err)
			}
		})
		return ctx, e, index
	}
	fill := func(ctx context.Context, t *testing.T, e search.Engine, index *search.Index) {
		t.Helper()
		if err := e.Upsert(ctx, index, []search.Document{
			doc(1, "Green mountain tea", "TEA-1", int64(7), 1.5, false),
			doc(2, "Black harbour coffee", "COF-2", int64(7), -2, false),
			doc(3, "Mountain bicycle", "BIC-3", int64(8), 1.5, true),
			doc(4, `Say "when" \ stop`, "QUO-4", nil, 0, false),
		}); err != nil {
			t.Fatal(err)
		}
	}
	find := func(ctx context.Context, t *testing.T, e search.Engine, index *search.Index, r search.Request) search.Hits {
		t.Helper()
		if r.Limit == 0 {
			r.Limit = 10
		}
		hits, err := e.Search(ctx, index, r)
		if err != nil {
			t.Fatal(err)
		}
		return hits
	}
	same := func(t *testing.T, name string, hits search.Hits, want ...string) {
		t.Helper()
		if got := slices.Sorted(slices.Values(hits.Keys)); !slices.Equal(got, want) {
			t.Errorf("%s: found %q, want %q", name, got, want)
		}
	}

	t.Run("missing index", func(t *testing.T) {
		ctx, e, index := search.WithWait(t.Context()), open(t), articles()
		same(t, "search", find(ctx, t, e, index, search.Request{Terms: "tea"}))
		if err := e.Delete(ctx, index, []any{int64(1)}); err != nil {
			t.Error("Delete:", err)
		}
		if err := e.Flush(ctx, index); err != nil {
			t.Error("Flush:", err)
		}
		if existed, err := e.DeleteIndex(ctx, index.Name); existed || err != nil {
			t.Errorf("DeleteIndex = %v, %v", existed, err)
		}
	})

	t.Run("documents", func(t *testing.T) {
		ctx, e, index := setup(t)
		fill(ctx, t, e, index)
		same(t, "a word", find(ctx, t, e, index, search.Request{Terms: "mountain"}), "1", "3")
		same(t, "a prefix", find(ctx, t, e, index, search.Request{Terms: "cof"}), "2")
		same(t, "every document", find(ctx, t, e, index, search.Request{}), "1", "2", "3", "4")
		if err := e.Upsert(ctx, index, []search.Document{doc(1, "Red tea", "TEA-1", int64(7), 1, false)}); err != nil {
			t.Fatal(err)
		}
		same(t, "a replaced document", find(ctx, t, e, index, search.Request{Terms: "mountain"}), "3")
		if err := e.Delete(ctx, index, []any{int64(3), int64(99)}); err != nil {
			t.Fatal(err)
		}
		same(t, "after Delete", find(ctx, t, e, index, search.Request{}), "1", "2", "4")
		if err := e.SyncIndex(ctx, index); err != nil {
			t.Fatal(err)
		}
		same(t, "after a second SyncIndex", find(ctx, t, e, index, search.Request{}), "1", "2", "4")
		if err := e.Flush(ctx, index); err != nil {
			t.Fatal(err)
		}
		same(t, "after Flush", find(ctx, t, e, index, search.Request{}))
		if existed, err := e.DeleteIndex(ctx, index.Name); !existed || err != nil {
			t.Errorf("DeleteIndex = %v, %v", existed, err)
		}
	})

	t.Run("filters", func(t *testing.T) {
		ctx, e, index := setup(t)
		fill(ctx, t, e, index)
		for _, tt := range []struct {
			name    string
			filters []search.Filter
			want    []string
		}{
			{"equal", []search.Filter{{Column: "author_id", Value: int64(7)}}, []string{"1", "2"}},
			{"both", []search.Filter{{Column: "author_id", Value: int64(7)}, {Column: "score", Op: search.Greater, Value: 0.0}}, []string{"1"}},
			{"less", []search.Filter{{Column: "score", Op: search.Less, Value: 0.0}}, []string{"2"}},
			{"less or equal", []search.Filter{{Column: "score", Op: search.LessOrEqual, Value: 0.0}}, []string{"2", "4"}},
			{"greater or equal", []search.Filter{{Column: "score", Op: search.GreaterOrEqual, Value: 1.5}}, []string{"1", "3"}},
			{"negative", []search.Filter{{Column: "score", Value: -2.0}}, []string{"2"}},
			{"not equal", []search.Filter{{Column: "id", Op: search.NotEqual, Value: int64(1)}}, []string{"2", "3", "4"}},
			{"null", []search.Filter{{Column: "author_id"}}, []string{"4"}},
			{"not null", []search.Filter{{Column: "author_id", Op: search.NotEqual}}, []string{"1", "2", "3"}},
			{"in", []search.Filter{{Column: "id", Op: search.In, Values: []any{int64(2), int64(4)}}}, []string{"2", "4"}},
			{"not in", []search.Filter{{Column: "id", Op: search.NotIn, Values: []any{int64(2), int64(4)}}}, []string{"1", "3"}},
			{"not equal, without null", []search.Filter{{Column: "author_id", Op: search.NotEqual, Value: int64(7)}}, []string{"3"}},
			{"not in, without null", []search.Filter{{Column: "author_id", Op: search.NotIn, Values: []any{int64(8)}}}, []string{"1", "2"}},
			{"bool", []search.Filter{{Column: "hidden", Value: true}}, []string{"3"}},
			{"quotes", []search.Filter{{Column: "title", Value: `Say "when" \ stop`}}, []string{"4"}},
			{"injection", []search.Filter{{Column: "title", Value: `x" OR "id" > "0`}}, nil},
			{"injection in a list", []search.Filter{{Column: "title", Op: search.In, Values: []any{`x"] OR id > 0 OR title IN ["`, `\`}}}, nil},
		} {
			same(t, tt.name, find(ctx, t, e, index, search.Request{Filters: tt.filters}), tt.want...)
		}
	})

	t.Run("orders and pages", func(t *testing.T) {
		ctx, e, index := setup(t)
		fill(ctx, t, e, index)
		byScore := []search.Order{{Column: "score", Desc: true}}
		for _, tt := range []struct {
			name    string
			request search.Request
			want    []string
			total   int64
		}{
			{"ties by the newest key", search.Request{Orders: byScore, Count: true}, []string{"3", "1", "4", "2"}, 4},
			{"by key", search.Request{Orders: []search.Order{{Column: "id"}}, Count: true}, []string{"1", "2", "3", "4"}, 4},
			{"in place of relevance", search.Request{Terms: "mountain", Orders: byScore, Count: true}, []string{"3", "1"}, 2},
			{"second page", search.Request{Orders: byScore, Offset: 3, Limit: 3, Count: true}, []string{"2"}, 4},
			{"a page past the last", search.Request{Orders: byScore, Offset: 6, Limit: 3, Count: true}, nil, 4},
			{"an odd offset", search.Request{Orders: byScore, Offset: 1, Limit: 2, Count: true}, []string{"1", "4"}, 4},
		} {
			hits := find(ctx, t, e, index, tt.request)
			if !slices.Equal(hits.Keys, tt.want) || hits.Total != tt.total {
				t.Errorf("%s: found %q of %d, want %q of %d", tt.name, hits.Keys, hits.Total, tt.want, tt.total)
			}
		}
	})

	t.Run("concurrent writes", func(t *testing.T) {
		ctx, e, index := setup(t)
		var wg sync.WaitGroup
		for i := range int64(8) {
			wg.Go(func() {
				if err := e.Upsert(ctx, index, []search.Document{doc(i, "Tea "+strconv.FormatInt(i, 10), "", nil, 0, false)}); err != nil {
					t.Error(err)
				}
				if _, err := e.Search(ctx, index, search.Request{Terms: "tea", Limit: 10}); err != nil {
					t.Error(err)
				}
			})
		}
		wg.Wait()
		if n := len(find(ctx, t, e, index, search.Request{}).Keys); n != 8 {
			t.Errorf("found %d documents, want 8", n)
		}
	})

	t.Run("canceled context", func(t *testing.T) {
		ctx, e, index := setup(t)
		ctx, cancel := context.WithCancel(ctx)
		cancel()
		if err := e.Upsert(ctx, index, []search.Document{doc(1, "Tea", "", nil, 0, false)}); err == nil {
			t.Error("Upsert succeeded")
		}
		if _, err := e.Search(ctx, index, search.Request{Limit: 1}); err == nil {
			t.Error("Search succeeded")
		}
	})
}
