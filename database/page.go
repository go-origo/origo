package db

import (
	"context"
	"reflect"

	"github.com/go-origo/origo/database/internal/plan"
)

// MaxPageSize is the largest page size; Config.MaxPageSize can lower it.
const MaxPageSize = 1000

// PageRequest asks for one page of a full or simple pagination; see Page.
type PageRequest = plan.PageReq

// CursorRequest asks for one page of a cursor pagination; see Cursor.
type CursorRequest = plan.CursorReq

// UpsertOption configures model.Upsert; see Conflict and UpdateColumns.
type UpsertOption = plan.UpsertOpt

// Conflict names the columns of the unique constraint an upsert targets.
func Conflict(columns ...string) UpsertOption { return plan.NewUpsert(false, columns) }

// UpdateColumns names the columns an upsert overwrites on conflict.
func UpdateColumns(columns ...string) UpsertOption { return plan.NewUpsert(true, columns) }

// Page requests page number (from 1) of size rows. Invalid values are
// reported by the paginating terminal, before any SQL.
func Page(number, size int) PageRequest { return plan.NewPage(number, size) }

// Cursor requests size rows after token, the NextCursor of the previous
// page; an empty token starts at the first row. Tokens are readable by
// clients and checked like any input: they carry order values, never
// authorization, and the query's filters apply on every page.
func Cursor(token string, size int) CursorRequest { return plan.NewCursor(token, size) }

// Paginator is one page of a full pagination.
type Paginator[T any] struct {
	Data        []T   `json:"data"`
	CurrentPage int   `json:"current_page"`
	PerPage     int   `json:"per_page"`
	Total       int64 `json:"total"`
	// LastPage is at least 1. A page past it has no Data.
	LastPage int64 `json:"last_page"`
}

// SimplePaginator is one page of a pagination without a total.
type SimplePaginator[T any] struct {
	Data        []T  `json:"data"`
	CurrentPage int  `json:"current_page"`
	PerPage     int  `json:"per_page"`
	HasMore     bool `json:"has_more"`
}

// CursorPaginator is one page of a cursor pagination.
type CursorPaginator[T any] struct {
	Data       []T    `json:"data"`
	PerPage    int    `json:"per_page"`
	NextCursor string `json:"next_cursor"`
	HasMore    bool   `json:"has_more"`
}

func init() {
	plan.PageCap = func(ctx context.Context) (int, error) {
		st, _, err := resolve(ctx)
		if err != nil {
			return 0, err
		}
		return st.maxPage, nil
	}
}

// LastPage returns the last page number for total rows, at least 1; 1 also
// for a size below 1.
func LastPage(total int64, size int) int64 {
	if total <= 0 || size < 1 {
		return 1
	}
	return (total + int64(size) - 1) / int64(size)
}

// pageable rejects table queries a pagination cannot window.
func pageable(q Builder) error {
	if err := q.q.Err(); err != nil {
		return err
	}
	_, lim := q.q.HasLimit()
	switch {
	case lim || q.q.HasOffset():
		return plan.Fail(ErrInvalidQuery, "paginate", "", "remove Limit and Offset; the page sets them")
	case q.q.Locked():
		return plan.Fail(ErrInvalidQuery, "paginate", "", "a page cannot lock rows")
	case !q.q.Ordered():
		return plan.Fail(ErrInvalidQuery, "paginate", "", "a table query needs an explicit deterministic order")
	}
	return nil
}

// Paginate returns page p of q's rows as R, plus the total count of the
// filtered query. q needs an order that is unique for stable pages.
func Paginate[R any](ctx context.Context, q Builder, p PageRequest) (Paginator[R], error) {
	if err := pageable(q); err != nil {
		return Paginator[R]{}, err
	}
	off, err := p.Window(ctx)
	if err != nil {
		return Paginator[R]{}, err
	}
	total, err := q.Count(ctx)
	if err != nil {
		return Paginator[R]{}, err
	}
	var rows []R
	if err := q.Limit(p.Size()).Offset(off).Get(ctx, &rows); err != nil {
		return Paginator[R]{}, err
	}
	return Paginator[R]{Data: rows, CurrentPage: p.Number(), PerPage: p.Size(), Total: total, LastPage: LastPage(total, p.Size())}, nil
}

// SimplePaginate returns page p of q's rows as R and whether more follow,
// reading one extra row instead of counting.
func SimplePaginate[R any](ctx context.Context, q Builder, p PageRequest) (SimplePaginator[R], error) {
	if err := pageable(q); err != nil {
		return SimplePaginator[R]{}, err
	}
	off, err := p.Window(ctx)
	if err != nil {
		return SimplePaginator[R]{}, err
	}
	var rows []R
	if err := q.Limit(p.Size()+1).Offset(off).Get(ctx, &rows); err != nil {
		return SimplePaginator[R]{}, err
	}
	more := len(rows) > p.Size()
	if more {
		rows = rows[:p.Size()]
	}
	return SimplePaginator[R]{Data: rows, CurrentPage: p.Number(), PerPage: p.Size(), HasMore: more}, nil
}

// CursorPaginate returns the rows after c's token, seeking on q's order
// columns instead of an offset. The order columns must be non-null fields of
// R and together unique (end with a key): the caller guarantees it.
func CursorPaginate[R any](ctx context.Context, q Builder, c CursorRequest) (CursorPaginator[R], error) {
	if err := pageable(q); err != nil {
		return CursorPaginator[R]{}, err
	}
	if q.q.Shaped() {
		return CursorPaginator[R]{}, plan.Fail(ErrUnsupported, "cursor", "", "cursor pagination of a grouped, joined, distinct or union query")
	}
	if q.q.RawOrdered() {
		return CursorPaginator[R]{}, plan.Fail(ErrUnsupported, "cursor", "", "cursor pagination cannot seek on a raw order")
	}
	if err := c.Check(ctx); err != nil {
		return CursorPaginator[R]{}, err
	}
	d, err := plan.Describe(reflect.TypeFor[R]())
	if err != nil {
		return CursorPaginator[R]{}, err
	}
	cols, desc := q.q.Orders()
	paths, types, err := plan.OrderFields(d, cols)
	if err != nil {
		return CursorPaginator[R]{}, err
	}
	// An order column missing from the result would leave its field zero
	// and the next cursor stuck on it.
	for _, c := range cols {
		if !q.q.Outputs(c) {
			return CursorPaginator[R]{}, plan.Fail(ErrInvalidQuery, "cursor", c, "select the order columns")
		}
	}
	page := q.q
	if c.Token() != "" {
		vals, err := plan.DecodeCursor(c.Token(), cols, desc, types)
		if err != nil {
			return CursorPaginator[R]{}, err
		}
		page = page.Where(plan.Seek(cols, desc, vals))
	}
	var rows []R
	if err := (Builder{page.Limit(c.Size() + 1)}).Get(ctx, &rows); err != nil {
		return CursorPaginator[R]{}, err
	}
	out := CursorPaginator[R]{PerPage: c.Size()}
	if len(rows) > c.Size() {
		rows, out.HasMore = rows[:c.Size()], true
		last := reflect.ValueOf(&rows[len(rows)-1]).Elem()
		vals := make([]reflect.Value, len(paths))
		for i, p := range paths {
			vals[i] = last.FieldByIndex(p)
		}
		if out.NextCursor, err = plan.EncodeCursor(cols, desc, vals); err != nil {
			return CursorPaginator[R]{}, err
		}
	}
	out.Data = rows
	return out, nil
}
