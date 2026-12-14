package db

import (
	"context"
	"iter"
	"reflect"

	"github.com/go-origo/origo/database/internal/plan"
)

// CursorRows yields q's rows as R one at a time from a single query, which
// holds one connection (or the transaction) until the loop ends; inside a
// transaction, run no other statement on it from the loop body. Breaking
// out of the loop closes the rows. An error is yielded once, last.
func CursorRows[R any](ctx context.Context, q Builder) iter.Seq2[R, error] {
	return typed[R](plan.Rows(ctx, q.q, describeOrNil[R](), false))
}

// Chunk yields q's rows as slices of up to n, one query per slice with
// LIMIT and OFFSET. q needs an order; rows written between batches can be
// skipped or repeated. Each slice is new: keep it after the next one.
func Chunk[R any](ctx context.Context, q Builder, n int) iter.Seq2[[]R, error] {
	return func(yield func([]R, error) bool) {
		d, err := plan.Describe(reflect.TypeFor[R]())
		if err != nil {
			yield(nil, err)
			return
		}
		for v, err := range plan.Chunks(ctx, q.q, d, false, n, nil) {
			if err != nil {
				yield(nil, err)
				return
			}
			if !yield(v.Interface().([]R), nil) {
				return
			}
		}
	}
}

// LazyByID yields q's rows as R, n per query, seeking on key, a column that
// is unique and increasing (such as the primary key), so writes between
// batches never repeat a row. q must not set an order.
func LazyByID[R any](ctx context.Context, q Builder, key string, n int) iter.Seq2[R, error] {
	return func(yield func(R, error) bool) {
		d, err := plan.Describe(reflect.TypeFor[R]())
		if err != nil {
			var zero R
			yield(zero, err)
			return
		}
		typed[R](plan.ByKey(ctx, q.q, d, false, key, n, nil))(yield)
	}
}

func describeOrNil[R any]() *plan.Desc {
	d, _ := plan.Describe(reflect.TypeFor[R]())
	return d
}

// typed converts an iterator of reflect values to R.
func typed[R any](seq iter.Seq2[reflect.Value, error]) iter.Seq2[R, error] {
	return func(yield func(R, error) bool) {
		if _, err := plan.Describe(reflect.TypeFor[R]()); err != nil {
			var zero R
			yield(zero, err)
			return
		}
		for v, err := range seq {
			var r R
			if err == nil {
				r = v.Interface().(R)
			}
			if !yield(r, err) {
				return
			}
		}
	}
}
