package search

import (
	"context"
	"encoding"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"slices"
	"strconv"
	"strings"

	db "github.com/go-origo/origo/database"
	"github.com/go-origo/origo/database/internal/plan"
	"github.com/go-origo/origo/database/model"
)

// maxHits is how many matches Get and Keys return without a Limit on an engine
// that keeps an index.
const maxHits = 1000

// Builder is an immutable search of models of type T; start one with Query.
// Every method returns a new Builder.
type Builder[T any] struct {
	terms  string
	where  []db.Predicate
	orders []Order
	limit  *int
	with   []string
}

// Query searches the models T for terms, which match as typed: % and _ stand for
// themselves. Blank terms match every model, so an empty search box lists them.
func Query[T any](terms string) Builder[T] {
	// A database refuses both, and nothing it stores contains them.
	terms = strings.ToValidUTF8(strings.ReplaceAll(terms, "\x00", ""), "")
	if strings.TrimSpace(terms) == "" {
		terms = ""
	}
	return Builder[T]{terms: terms}
}

// Where keeps the models that satisfy every condition: a comparison, a list, a
// range or a null test of database, or And of them, on the key or a column
// tagged filterable:
//
//	search.Query[models.Post](in.Q).Where(db.Eq("author_id", in.Author), db.GT("likes", 10))
//
// Another condition, such as Or or Like, and another column fail with
// ErrInvalidQuery on every engine, before any query.
//
// An engine that keeps an index compares the conditions with what the index holds,
// and the database checks them again on the rows found: a row that changed since
// is not returned, but Paginator.Total may count it.
func (b Builder[T]) Where(conditions ...db.Predicate) Builder[T] {
	b.where = slices.Concat(b.where, conditions)
	return b
}

// OrderBy sorts by column, the key or one tagged sortable, in place of
// relevance. Later calls break ties, and then the newest key comes first.
func (b Builder[T]) OrderBy(column string) Builder[T] { return b.order(column, false) }

// OrderByDesc is OrderBy in descending order.
func (b Builder[T]) OrderByDesc(column string) Builder[T] { return b.order(column, true) }

func (b Builder[T]) order(column string, desc bool) Builder[T] {
	b.orders = append(slices.Clip(b.orders), Order{column, desc})
	return b
}

// Limit makes Get and Keys return at most n models, from 1. Without it the
// database engine returns every match, and the others the first 1,000. Meilisearch
// never returns more than the index's pagination.maxTotalHits setting, 1,000 by
// default.
func (b Builder[T]) Limit(n int) Builder[T] {
	b.limit = &n
	return b
}

// With loads relationships of the models found, as in model.Builder.With.
func (b Builder[T]) With(paths ...string) Builder[T] {
	b.with = slices.Concat(b.with, paths)
	return b
}

// Get returns the models found, best match first; an empty result is a non-nil
// empty slice.
func (b Builder[T]) Get(ctx context.Context) ([]T, error) {
	r, err := b.prepare(ctx)
	if err != nil {
		return nil, err
	}
	if r.engine == nil {
		return r.query.Get(ctx)
	}
	hits, err := r.search(ctx, 0, r.limit, false)
	if err != nil {
		return nil, err
	}
	return b.load(ctx, r, hits.Keys)
}

// First returns the best match, or an error matching db.ErrNotFound.
func (b Builder[T]) First(ctx context.Context) (T, error) {
	var zero T
	found, err := b.Limit(1).Get(ctx)
	if err != nil {
		return zero, err
	}
	if len(found) == 0 {
		return zero, &db.Error{Kind: db.ErrNotFound}
	}
	return found[0], nil
}

// Keys returns the keys of the models found, in the type of the model's key.
func (b Builder[T]) Keys(ctx context.Context) ([]any, error) {
	r, err := b.prepare(ctx)
	if err != nil {
		return nil, err
	}
	b.with = nil
	var rows []T
	if r.engine == nil {
		rows, err = b.database(r.index).Get(ctx)
	} else {
		var hits Hits
		if hits, err = r.search(ctx, 0, r.limit, false); err == nil {
			rows, err = b.load(ctx, r, hits.Keys)
		}
	}
	if err != nil {
		return nil, err
	}
	keys := make([]any, len(rows))
	for i, row := range reflected(rows) {
		keys[i] = row.FieldByIndex(r.index.Key.path).Interface()
	}
	return keys, nil
}

// Paginate returns page p of the models found, with their total. An engine that
// keeps an index counts what the index holds, so while it is behind, the total may
// include rows that the pages leave out. Meilisearch
// counts and pages through at most 1,000 matches unless the index's
// pagination.maxTotalHits setting says otherwise. Limit does not apply.
func (b Builder[T]) Paginate(ctx context.Context, p db.PageRequest) (db.Paginator[T], error) {
	b.limit = nil
	r, err := b.prepare(ctx)
	if err != nil {
		return db.Paginator[T]{}, err
	}
	if r.engine == nil {
		return r.query.Paginate(ctx, p)
	}
	offset, err := p.Window(ctx)
	if err != nil {
		return db.Paginator[T]{}, err
	}
	hits, err := r.search(ctx, offset, p.Size(), true)
	if err != nil {
		return db.Paginator[T]{}, err
	}
	rows, err := b.load(ctx, r, hits.Keys)
	if err != nil {
		return db.Paginator[T]{}, err
	}
	return db.Paginator[T]{Data: rows, CurrentPage: p.Number(), PerPage: p.Size(), Total: hits.Total, LastPage: db.LastPage(hits.Total, p.Size())}, nil
}

// run is a checked search: query on the database engine, request on another.
type run[T any] struct {
	engine  Engine
	index   *index
	query   model.Builder[T]
	request Request
	limit   int
}

func (b Builder[T]) prepare(ctx context.Context) (run[T], error) {
	s, ix, err := of(ctx, reflect.TypeFor[T]())
	if err != nil {
		return run[T]{}, err
	}
	r := run[T]{engine: s.engine, index: ix, limit: maxHits, request: Request{Terms: b.terms, Orders: b.orders}}
	var errs []error
	if b.limit != nil {
		if r.limit = *b.limit; r.limit < 1 {
			errs = append(errs, invalid("Limit must be at least 1"))
		}
	}
	for _, p := range b.where {
		conditions, ok := p.Comparisons()
		if !ok {
			// The database package says what is wrong with an invalid one.
			if _, _, err := model.Query[T]().Where(p).ToSQL(); err != nil {
				errs = append(errs, err)
			} else {
				errs = append(errs, invalid("Where takes comparisons of a column with a value, lists, ranges and null tests, joined with And"))
			}
			continue
		}
		for _, c := range conditions {
			err := ix.field(c.Column, "filter", "filterable", func(f Field) bool { return f.Filter })
			if err == nil && s.engine != nil {
				r.request.Filters, err = filter(r.request.Filters, c)
			}
			errs = append(errs, err)
		}
	}
	for _, o := range b.orders {
		errs = append(errs, ix.field(o.Column, "sort", "sortable", func(f Field) bool { return f.Sort }))
	}
	if err := errors.Join(errs...); err != nil {
		return run[T]{}, err
	}
	if s.engine == nil {
		r.query = b.database(ix)
	}
	return r, nil
}

// database returns the search as a query of the model's table.
func (b Builder[T]) database(ix *index) model.Builder[T] {
	q := indexed[T]().With(b.with...)
	if len(b.where) > 0 {
		q = q.Where(b.where...)
	}
	if b.terms != "" {
		var matches []db.Predicate
		for _, f := range ix.Text() {
			pattern := escape(b.terms) + "%"
			if f.Match == Contains {
				pattern = "%" + pattern
			}
			// The name comes from the model, which accepts only plain names.
			matches = append(matches, db.Cond(db.Raw(`lower("`+f.Column+`") LIKE lower(?) ESCAPE '!'`, pattern)))
		}
		q = q.Where(db.Or(matches...))
	}
	for _, o := range b.orders {
		if o.Desc {
			q = q.OrderByDesc(o.Column)
		} else {
			q = q.OrderBy(o.Column)
		}
	}
	if !slices.ContainsFunc(b.orders, func(o Order) bool { return o.Column == ix.Key.Column }) {
		q = q.OrderByDesc(ix.Key.Column)
	}
	if b.limit != nil {
		q = q.Limit(*b.limit)
	}
	return q
}

var escaper = strings.NewReplacer("!", "!!", "%", "!%", "_", "!_")

// escape returns terms as a LIKE pattern with ESCAPE '!' that matches only them.
func escape(terms string) string { return escaper.Replace(terms) }

// filter appends condition c to filters, with its values as documents hold them.
func filter(filters []Filter, c plan.Comparison) ([]Filter, error) {
	args := make([]any, len(c.Args))
	for i, arg := range c.Args {
		v, err := value(arg)
		if err != nil {
			return nil, fmt.Errorf("the filter by %s: %w", c.Column, err)
		}
		args[i] = v
	}
	f := Filter{Column: c.Column}
	switch c.Op {
	case plan.OpIsNull:
		return append(filters, f), nil
	case plan.OpNotNull:
		f.Op = NotEqual
		return append(filters, f), nil
	case plan.OpIn, plan.OpNotIn:
		f.Op, f.Values = In, args
		if c.Op == plan.OpNotIn {
			f.Op = NotIn
		}
		return append(filters, f), nil
	case plan.OpBetween:
		return append(filters, Filter{Column: c.Column, Op: GreaterOrEqual, Value: args[0]}, Filter{Column: c.Column, Op: LessOrEqual, Value: args[1]}), nil
	}
	f.Value = args[0]
	f.Op = map[plan.Op]Op{plan.OpEq: Equal, plan.OpNe: NotEqual, plan.OpLT: Less, plan.OpLTE: LessOrEqual, plan.OpGT: Greater, plan.OpGTE: GreaterOrEqual}[c.Op]
	return append(filters, f), nil
}

func (r run[T]) search(ctx context.Context, offset, limit int, count bool) (Hits, error) {
	r.request.Offset, r.request.Limit, r.request.Count = offset, limit, count
	hits, err := r.engine.Search(ctx, &r.index.Index, r.request)
	if hits.Missing {
		r.index.missing.Do(func() {
			slog.WarnContext(ctx, "search: the index does not exist, so searches find nothing: run search:index and search:import", "index", r.index.Name)
		})
	}
	return hits, err
}

// load returns the models with keys, in that order, without those that are gone or
// no longer satisfy the conditions: the index may be behind.
func (b Builder[T]) load(ctx context.Context, r run[T], texts []string) ([]T, error) {
	keys, err := r.index.keys(texts)
	if err != nil {
		return nil, err
	}
	found := make(map[string]reflect.Value, len(keys))
	for some := range slices.Chunk(keys, chunkSize) {
		rows, err := indexed[T]().Where(append([]db.Predicate{db.In(r.index.Key.Column, some...)}, b.where...)...).With(b.with...).Get(ctx)
		if err != nil {
			return nil, err
		}
		for _, row := range reflected(rows) {
			key, err := value(row.FieldByIndex(r.index.Key.path).Interface())
			if err != nil {
				return nil, err
			}
			found[text(key)] = row
		}
	}
	out := make([]T, 0, len(found))
	for _, t := range texts {
		if row, ok := found[t]; ok {
			out = append(out, row.Interface().(T))
		}
	}
	return out, nil
}

// text returns a key, as value returns it, as Hits.Keys holds it.
func text(key any) string { return fmt.Sprint(key) }

// keys returns the keys an engine found in the type of the model's key.
func (ix *index) keys(texts []string) ([]any, error) {
	keys := make([]any, len(texts))
	for i, t := range texts {
		key := reflect.New(ix.Model.FieldByIndex(ix.Key.path).Type)
		var err error
		if u, ok := key.Interface().(encoding.TextUnmarshaler); ok {
			err = u.UnmarshalText([]byte(t))
		} else {
			switch v := key.Elem(); {
			case v.Kind() == reflect.String:
				v.SetString(t)
			case v.CanInt():
				var n int64
				n, err = strconv.ParseInt(t, 10, v.Type().Bits())
				v.SetInt(n)
			case v.CanUint():
				var n uint64
				n, err = strconv.ParseUint(t, 10, v.Type().Bits())
				v.SetUint(n)
			default:
				err = errors.ErrUnsupported
			}
		}
		if err != nil {
			// err may quote the key, which is what the index holds.
			return nil, fmt.Errorf("search: index %s holds a key that is not one of %s: run search:import --fresh", ix.Name, ix.Model)
		}
		keys[i] = key.Elem().Interface()
	}
	return keys, nil
}
