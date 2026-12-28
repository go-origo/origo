package search

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strconv"
	"strings"
	"sync"

	db "github.com/go-origo/origo/database"
	"github.com/go-origo/origo/database/internal/plan"
	"github.com/go-origo/origo/database/model"
)

// Model is a searchable model for Config.Models; see Of.
type Model struct{ source *source }

// source is what the module does with the rows of a model type.
type source struct {
	typ reflect.Type
	// scoped is set when the model has a SearchIndexed method, and err when that
	// method has another signature.
	scoped bool
	err    error
	// read returns the rows with keys that SearchIndexed keeps.
	read func(ctx context.Context, column string, keys []any) ([]reflect.Value, error)
	// owns reports whether Sync accepts models for this model.
	owns func(models any) bool
	// each calls fn with the rows of models, which owns accepted, or nil for every
	// row that SearchIndexed keeps, up to chunkSize at a time.
	each func(ctx context.Context, models any, fn func(rows []reflect.Value) error) error
}

// Of makes T searchable:
//
//	origo.Section[search.Config](cfg).Models = []search.Model{search.Of[models.Post]()}
//
// T is a model of origo/database with at least one text or prefix field.
func Of[T any]() Model {
	s := &source{typ: reflect.TypeFor[T]()}
	if _, s.scoped = any(new(T)).(scoped[T]); !s.scoped {
		if _, other := reflect.TypeFor[*T]().MethodByName("SearchIndexed"); other {
			s.err = fmt.Errorf("%s.SearchIndexed must be func(q model.Builder[%[1]s]) model.Builder[%[1]s]", s.typ)
		}
	}
	s.read = func(ctx context.Context, column string, keys []any) ([]reflect.Value, error) {
		rows, err := indexed[T]().Where(db.In(column, keys...)).Get(ctx)
		return reflected(rows), err
	}
	s.owns = func(models any) bool {
		switch models.(type) {
		case *T, []T, model.Builder[T], T:
			return true
		}
		return false
	}
	s.each = func(ctx context.Context, models any, fn func([]reflect.Value) error) error {
		q := indexed[T]()
		switch m := models.(type) {
		case model.Builder[T]:
			q = m
		case []T:
			return chunk(m, fn)
		case *T:
			if m == nil {
				return invalid("Sync of a nil *%s", s.typ)
			}
			return chunk([]T{*m}, fn)
		case T:
			return chunk([]T{m}, fn)
		}
		rows := make([]T, 0, chunkSize)
		for row, err := range q.LazyByID(ctx, chunkSize) {
			if err != nil {
				return err
			}
			if rows = append(rows, row); len(rows) == chunkSize {
				if err := chunk(rows, fn); err != nil {
					return err
				}
				rows = rows[:0]
			}
		}
		return chunk(rows, fn)
	}
	return Model{s}
}

type scoped[T any] interface {
	SearchIndexed(q model.Builder[T]) model.Builder[T]
}

// indexed returns a query of the rows that a search of T may find.
func indexed[T any]() model.Builder[T] {
	q := model.Query[T]()
	if m, ok := any(new(T)).(scoped[T]); ok {
		q = q.Scope(m.SearchIndexed)
	}
	return q
}

func reflected[T any](rows []T) []reflect.Value {
	out := make([]reflect.Value, len(rows))
	for i := range rows {
		out[i] = reflect.ValueOf(&rows[i]).Elem()
	}
	return out
}

// chunk calls fn with rows, up to chunkSize at a time.
func chunk[T any](rows []T, fn func([]reflect.Value) error) error {
	for len(rows) > 0 {
		n := min(len(rows), chunkSize)
		if err := fn(reflected(rows[:n])); err != nil {
			return err
		}
		rows = rows[n:]
	}
	return nil
}

type index struct {
	Index
	*source
	// desc describes the model to name the columns it has without a tag.
	desc *plan.Desc
	// missing logs once that the engine has no such index.
	missing sync.Once
}

// declare reads the search tags of c.Models.
func declare(c Config) ([]*index, error) {
	var errs []error
	if strings.Trim(c.Prefix, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_-") != "" {
		errs = append(errs, errors.New("SEARCH_PREFIX must be letters, digits, - and _"))
	}
	names := map[string]reflect.Type{}
	models := make([]*index, 0, len(c.Models))
	for _, m := range c.Models {
		if m.source == nil {
			errs = append(errs, errors.New("a model of search.Config.Models is empty: use search.Of[T]()"))
			continue
		}
		ix, err := m.source.declare(c.Prefix)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if t, ok := names[ix.Name]; ok {
			errs = append(errs, fmt.Errorf("%s and %s of search.Config.Models have the same index %s", t, ix.typ, ix.Name))
			continue
		}
		names[ix.Name] = ix.typ
		models = append(models, ix)
	}
	return models, errors.Join(errs...)
}

func (s *source) declare(prefix string) (*index, error) {
	if s.err != nil {
		return nil, s.err
	}
	d, err := plan.DescribeModel(s.typ)
	if err != nil {
		return nil, err
	}
	pk := d.Columns[d.PK]
	ix := &index{source: s, desc: d, Index: Index{
		Name:  prefix + strings.ReplaceAll(d.Table, ".", "_"),
		Model: s.typ,
		Key:   Field{Column: pk.Name, Weight: 1, Filter: true, Sort: true, path: pk.Path},
	}}
	var errs []error
	columns := map[string]bool{}
	for _, c := range d.Columns {
		sf := s.typ.FieldByIndex(c.Path)
		columns[fmt.Sprint(c.Path)] = true
		tag, ok := sf.Tag.Lookup("search")
		if !ok {
			continue
		}
		f, err := parseTag(tag, sf.Type, c.PK)
		if err == nil && c.JSON {
			err = errors.New("a JSON column cannot be searched")
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("%s.%s: the search tag: %w", s.typ, c.Field, err))
			continue
		}
		f.Column, f.path = c.Name, c.Path
		ix.Fields = append(ix.Fields, f)
	}
	for _, sf := range reflect.VisibleFields(s.typ) {
		if _, ok := sf.Tag.Lookup("search"); ok && !columns[fmt.Sprint(sf.Index)] {
			errs = append(errs, fmt.Errorf("%s.%s has a search tag but is not a column", s.typ, sf.Name))
		}
	}
	if len(errs) == 0 && len(ix.Text()) == 0 {
		errs = append(errs, fmt.Errorf(`%s has nothing to search: tag a string field with search:"text" or search:"prefix"`, s.typ))
	}
	if len(errs) > 0 {
		return nil, errors.Join(errs...)
	}
	return ix, nil
}

func parseTag(tag string, t reflect.Type, key bool) (Field, error) {
	f := Field{Weight: 1}
	weighted := false
	for option := range strings.SplitSeq(tag, ",") {
		var match Match
		switch option = strings.TrimSpace(option); option {
		case "text":
			match = Contains
		case "prefix":
			match = Prefix
		case "filterable":
			f.Filter = true
			continue
		case "sortable":
			f.Sort = true
			continue
		default:
			digits, ok := strings.CutPrefix(option, "weight=")
			n, err := strconv.Atoi(digits)
			if !ok || err != nil || n < 1 {
				return f, fmt.Errorf("%q is not one of text, prefix, weight=N from 1, filterable and sortable", option)
			}
			f.Weight, weighted = n, true
			continue
		}
		if f.Match != NoMatch {
			return f, errors.New("use one of text and prefix")
		}
		f.Match = match
	}
	switch {
	case f.Match != NoMatch && key:
		return f, errors.New("the key is not text: remove text or prefix")
	case weighted && f.Match == NoMatch:
		return f, errors.New("a weight needs text or prefix")
	case f.Match != NoMatch && t.Kind() != reflect.String && (t.Kind() != reflect.Pointer || t.Elem().Kind() != reflect.String):
		return f, errors.New("text and prefix need a string field")
	case !indexable(t):
		return f, errors.New("the field must be a string, number, bool, time.Time or encoding.TextMarshaler")
	}
	return f, nil
}

// field returns the field of column and whether ok accepts it.
func (ix *index) field(column, action, option string, ok func(Field) bool) error {
	if column == ix.Key.Column {
		return nil
	}
	for _, f := range ix.Fields {
		if f.Column == column && ok(f) {
			return nil
		}
	}
	if i, found := ix.desc.Lookup(column); found {
		return invalid("cannot %s %s by %s: add %s to the search tag of %s", action, ix.Model, column, option, ix.desc.Columns[i].Field)
	}
	return invalid("%s has no column %q", ix.Model, column)
}
