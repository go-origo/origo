package search

import (
	"context"
	"encoding"
	"errors"
	"fmt"
	"reflect"
	"strconv"
	"strings"
	"time"

	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/channel"
)

// ErrInvalidQuery is matched by the errors of a search or a sync that the app
// wrote wrong, such as a filter by a column without the filterable tag. Clients
// see an internal error.
var ErrInvalidQuery = errors.New("search: invalid query")

// ErrUnavailable is matched by the errors of an engine that does not answer.
// Commands return it without declaring it: clients see 503, search_unavailable.
var ErrUnavailable error = unavailable{}

type unavailable struct{}

func (unavailable) Error() string { return "search is not available, try again later" }

// Unwrap returns the public error that the channels show.
func (unavailable) Unwrap() error {
	return core.ChannelError(channel.Key{}, core.CategoryUnavailable, "search_unavailable", unavailable{}.Error())
}

func invalid(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalidQuery, fmt.Sprintf(format, args...))
}

// Engine keeps an index of documents for each searchable model and answers
// searches with their keys. It never sees a row or a query. It must be safe for
// concurrent use, and its errors must not hold a credential or the content of a
// document. An error of an engine that does not answer wraps ErrUnavailable.
//
// Upsert, Delete, Flush and DeleteIndex may return before the engine has applied
// the change, except when Waits(ctx) is true.
type Engine interface {
	// Upsert stores documents, replacing those with their keys. It creates a
	// missing index. When the engine accepts no such key for some of them, it
	// stores the others and returns a *KeyError.
	Upsert(ctx context.Context, index *Index, documents []Document) error
	// Delete removes the documents with keys, each as Document.Key holds it. Keys
	// the index does not hold, and a missing index, are not an error.
	Delete(ctx context.Context, index *Index, keys []any) error
	// Search returns the keys of the documents that match request. A missing index
	// has none.
	Search(ctx context.Context, index *Index, request Request) (Hits, error)
	// Flush removes every document. A missing index is not an error.
	Flush(ctx context.Context, index *Index) error
	// SyncIndex creates a missing index and sends it the settings its fields say,
	// such as the filterable ones. It returns once they apply.
	SyncIndex(ctx context.Context, index *Index) error
	// DeleteIndex deletes the index called name and reports whether it existed.
	DeleteIndex(ctx context.Context, name string) (bool, error)
}

// KeyError is the error of an Engine.Upsert that stored the documents, except
// those whose key the engine does not accept.
type KeyError struct {
	Keys []any
	// Rule says which keys the engine accepts.
	Rule string
}

// Error names the first keys.
func (e *KeyError) Error() string {
	const most = 5
	names := make([]string, 0, most)
	for _, key := range e.Keys[:min(len(e.Keys), most)] {
		names = append(names, fmt.Sprintf("%.80q", fmt.Sprint(key)))
	}
	msg := strings.Join(names, ", ")
	if more := len(e.Keys) - most; more > 0 {
		msg += fmt.Sprintf(" and %d more", more)
	}
	return "search: the engine does not accept the key of " + strconv.Itoa(len(e.Keys)) + " rows, which are not indexed: " + msg + ": " + e.Rule
}

// bounded is an Engine whose calls end after timeout, except those that wait for
// the engine, so that one that hangs does not hold up a request.
type bounded struct {
	Engine
	timeout time.Duration
}

func (b bounded) do(ctx context.Context, call func(context.Context) error) error {
	if Waits(ctx) {
		return call(ctx)
	}
	limited, cancel := context.WithTimeout(ctx, b.timeout)
	defer cancel()
	err := call(limited)
	if err != nil && ctx.Err() == nil && limited.Err() != nil {
		return fmt.Errorf("%w: no answer in %s, see SEARCH_TIMEOUT", ErrUnavailable, b.timeout)
	}
	return err
}

func (b bounded) Upsert(ctx context.Context, index *Index, documents []Document) error {
	return b.do(ctx, func(ctx context.Context) error { return b.Engine.Upsert(ctx, index, documents) })
}

func (b bounded) Delete(ctx context.Context, index *Index, keys []any) error {
	return b.do(ctx, func(ctx context.Context) error { return b.Engine.Delete(ctx, index, keys) })
}

func (b bounded) Search(ctx context.Context, index *Index, request Request) (Hits, error) {
	var hits Hits
	err := b.do(ctx, func(ctx context.Context) (err error) {
		hits, err = b.Engine.Search(ctx, index, request)
		return err
	})
	return hits, err
}

type waitKey struct{}

// WithWait returns a ctx for which engines wait until their changes apply, as in
// the commands of Console. Tests of an engine use it too.
func WithWait(ctx context.Context) context.Context { return context.WithValue(ctx, waitKey{}, true) }

// Waits reports whether an Engine must wait until its change applies; see
// WithWait.
func Waits(ctx context.Context) bool { return ctx.Value(waitKey{}) != nil }

// Index is what the search tags of a model declare.
type Index struct {
	// Name is the name of the index: SEARCH_PREFIX and the table of the model,
	// with _ in place of a dot.
	Name string
	// Model is the type of the model.
	Model reflect.Type
	// Key is the key of the model, which every document holds and every search may
	// filter and sort by.
	Key Field
	// Fields are the tagged fields, in the order of the struct. The key is one of
	// them only when it has a tag.
	Fields []Field
}

// Field is a tagged field of a model.
type Field struct {
	// Column is the name of the field in documents, filters and orders.
	Column string
	// Match is how the terms match the field.
	Match Match
	// Weight is how much a match in the field counts, at least 1.
	Weight int
	// Filter and Sort report whether a search may filter and sort by the field.
	Filter, Sort bool

	path []int
}

// Match is how the terms of a search match a field.
type Match int

const (
	// NoMatch is a field that the terms do not match, such as one that is only
	// filterable.
	NoMatch Match = iota
	// Contains is a text field.
	Contains
	// Prefix is a prefix field.
	Prefix
)

// Text returns the fields that the terms match.
func (ix *Index) Text() []Field {
	var text []Field
	for _, f := range ix.Fields {
		if f.Match != NoMatch {
			text = append(text, f)
		}
	}
	return text
}

// Document is a row as an index stores it.
type Document struct {
	// Key is the key of the row: an int64, a uint64 or a string.
	Key any
	// Values holds the key and the tagged fields by column: a string, int64,
	// uint64, float64 or bool, a time as Unix seconds, or nil for a nil pointer.
	Values map[string]any
}

// Op is the operator of a Filter.
type Op int

// The operators of a Filter.
const (
	Equal Op = iota
	NotEqual
	Less
	LessOrEqual
	Greater
	GreaterOrEqual
	In
	NotIn
)

// Filter is a condition on a column. Its values are as documents hold them.
type Filter struct {
	Column string
	Op     Op
	// Value is what the column is compared with. Equal and NotEqual with nil mean
	// that the column is null, or is not. As in SQL, NotEqual with a value and NotIn
	// leave out the documents where the column is null.
	Value any
	// Values are the values of In and NotIn, at least one and none of them nil.
	Values []any
}

// Order sorts by a column.
type Order struct {
	Column string
	Desc   bool
}

// Request is what a search asks an Engine.
type Request struct {
	// Terms are what the user typed, or "" for every document.
	Terms string
	// Filters are the conditions a document must all pass.
	Filters []Filter
	// Orders replace the order by relevance. Documents that tie on all of them
	// follow by key, the newest first.
	Orders []Order
	// Offset skips the first matches. Limit, at least 1, is how many to return.
	Offset, Limit int
	// Count asks for Hits.Total.
	Count bool
}

// Hits is the answer to a Request.
type Hits struct {
	// Keys are the keys of the documents in order, as text, such as "42".
	Keys []string
	// Total is the number of matches in all, when Request.Count is set.
	Total int64
	// Missing reports that the index does not exist, which the app logs once.
	Missing bool
}

type discard struct{}

func (discard) Upsert(context.Context, *Index, []Document) error      { return nil }
func (discard) Delete(context.Context, *Index, []any) error           { return nil }
func (discard) Search(context.Context, *Index, Request) (Hits, error) { return Hits{}, nil }
func (discard) Flush(context.Context, *Index) error                   { return nil }
func (discard) SyncIndex(context.Context, *Index) error               { return nil }
func (discard) DeleteIndex(context.Context, string) (bool, error)     { return false, nil }

var (
	textMarshaler = reflect.TypeFor[encoding.TextMarshaler]()
	timeType      = reflect.TypeFor[time.Time]()
)

// indexable reports whether value converts values of type t.
func indexable(t reflect.Type) bool {
	if t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if t == timeType || t.Implements(textMarshaler) {
		return true
	}
	switch t.Kind() {
	case reflect.String, reflect.Bool, reflect.Float32, reflect.Float64,
		reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return true
	}
	return false
}

// value returns v as documents hold it, see Document.Values. An error never
// quotes v.
func value(v any) (any, error) {
	rv := reflect.ValueOf(v)
	if rv.Kind() == reflect.Pointer {
		if rv.IsNil() {
			return nil, nil
		}
		rv = rv.Elem()
	}
	if !rv.IsValid() {
		return nil, nil
	}
	switch x := rv.Interface().(type) {
	case time.Time:
		return x.Unix(), nil
	case encoding.TextMarshaler:
		text, err := x.MarshalText()
		if err != nil {
			return nil, invalid("a value of type %s has no text", rv.Type())
		}
		return string(text), nil
	}
	switch rv.Kind() {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return rv.Int(), nil
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return rv.Uint(), nil
	case reflect.Float32, reflect.Float64:
		return rv.Float(), nil
	case reflect.String:
		return rv.String(), nil
	case reflect.Bool:
		return rv.Bool(), nil
	}
	return nil, invalid("a value of type %s: use a string, number, bool or time.Time", rv.Type())
}

// document returns the document of row, a T.
func (ix *index) document(row reflect.Value) (Document, error) {
	key, err := value(row.FieldByIndex(ix.Key.path).Interface())
	if err != nil {
		return Document{}, err
	}
	doc := Document{Key: key, Values: make(map[string]any, len(ix.Fields)+1)}
	for _, f := range ix.Fields {
		if doc.Values[f.Column], err = value(row.FieldByIndex(f.path).Interface()); err != nil {
			return Document{}, err
		}
	}
	doc.Values[ix.Key.Column] = key
	return doc, nil
}
