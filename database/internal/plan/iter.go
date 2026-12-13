package plan

import (
	"context"
	"iter"
	"reflect"
)

// Rows yields the rows of q one at a time from one query, which holds its
// connection until the loop ends. An early break closes the rows.
func Rows(ctx context.Context, q Query, d *Desc, strict bool) iter.Seq2[reflect.Value, error] {
	return func(yield func(reflect.Value, error) bool) {
		st, err := q.SelectStmt(All)
		if err != nil {
			yield(reflect.Value{}, err)
			return
		}
		stopped := false
		err = Stream(ctx, st, d, strict, func(v reflect.Value) bool {
			if !yield(v, nil) {
				stopped = true
				return false
			}
			return true
		})
		if err != nil && !stopped {
			yield(reflect.Value{}, err)
		}
	}
}

func iterable(q Query, clause string) error {
	if err := q.Err(); err != nil {
		return err
	}
	if q.hasLimit || q.hasOffset || q.lock != lockNone || q.skipLocked {
		return q.fail(Fail(ErrInvalidQuery, clause, "", "remove Limit, Offset and locks; the iterator sets the window")).err
	}
	return nil
}

// Chunks yields q's rows in slices of up to n, one LIMIT/OFFSET query each.
// q must be ordered. Writes between batches can shift rows across them.
// load, when not nil, runs on each batch before it is yielded.
func Chunks(ctx context.Context, q Query, d *Desc, strict bool, n int, load func(reflect.Value) error) iter.Seq2[reflect.Value, error] {
	return func(yield func(reflect.Value, error) bool) {
		if err := iterable(q, "chunk"); err != nil {
			yield(reflect.Value{}, err)
			return
		}
		if n < 1 || n > maxParams {
			yield(reflect.Value{}, Fail(ErrInvalidQuery, "chunk", "", "the chunk size must be between 1 and 65535"))
			return
		}
		if len(q.orders) == 0 {
			yield(reflect.Value{}, Fail(ErrInvalidQuery, "chunk", "", "Chunk needs an explicit order"))
			return
		}
		for off := 0; ; off += n {
			if err := ctx.Err(); err != nil {
				yield(reflect.Value{}, Wrap(nil, "operation canceled", "", err))
				return
			}
			st, err := q.Limit(n).Offset(off).SelectStmt(All)
			if err != nil {
				yield(reflect.Value{}, err)
				return
			}
			rows, err := Select(ctx, st, d, strict, 0)
			if err == nil && load != nil && rows.Len() > 0 {
				err = load(rows)
			}
			if err != nil {
				yield(reflect.Value{}, err)
				return
			}
			if rows.Len() == 0 || !yield(rows, nil) || rows.Len() < n {
				return
			}
		}
	}
}

// ByKey yields q's rows, n per query, seeking on the strictly increasing
// unique column key (path in d) instead of an offset. q must not order.
func ByKey(ctx context.Context, q Query, d *Desc, strict bool, key string, n int, load func(reflect.Value) error) iter.Seq2[reflect.Value, error] {
	return func(yield func(reflect.Value, error) bool) {
		if err := iterable(q, "lazy by id"); err != nil {
			yield(reflect.Value{}, err)
			return
		}
		if len(q.orders) > 0 {
			yield(reflect.Value{}, Fail(ErrInvalidQuery, "lazy by id", "", "LazyByID orders by the key; remove OrderBy"))
			return
		}
		// The seek condition would filter only the first branch of a union
		// (repeating the others forever) and the rows of a grouped, joined
		// or distinct query are not keyed rows of its table.
		if q.Shaped() {
			yield(reflect.Value{}, Fail(ErrUnsupported, "lazy by id", "", "LazyByID of a grouped, joined, distinct or union query"))
			return
		}
		if !q.Outputs(key) {
			yield(reflect.Value{}, Fail(ErrInvalidQuery, "lazy by id", key, "select the key column"))
			return
		}
		if n < 1 || n > maxParams {
			yield(reflect.Value{}, Fail(ErrInvalidQuery, "lazy by id", "", "the batch size must be between 1 and 65535"))
			return
		}
		paths, _, err := OrderFields(d, []string{key})
		if err != nil {
			yield(reflect.Value{}, err)
			return
		}
		base := q.Order(key, false).Limit(n)
		var last any
		for {
			if err := ctx.Err(); err != nil {
				yield(reflect.Value{}, Wrap(nil, "operation canceled", "", err))
				return
			}
			page := base
			if last != nil {
				page = page.Where(Compare(OpGT, key, last))
			}
			st, err := page.SelectStmt(All)
			if err != nil {
				yield(reflect.Value{}, err)
				return
			}
			rows, err := Select(ctx, st, d, strict, 0)
			if err == nil && load != nil && rows.Len() > 0 {
				err = load(rows)
			}
			if err != nil {
				yield(reflect.Value{}, err)
				return
			}
			for i := range rows.Len() {
				if !yield(rows.Index(i), nil) {
					return
				}
			}
			if rows.Len() < n {
				return
			}
			last = rows.Index(rows.Len() - 1).FieldByIndex(paths[0]).Interface()
		}
	}
}
