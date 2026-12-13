package db

import (
	"context"
	"database/sql"
	"reflect"

	"github.com/go-origo/origo/database/internal/plan"
)

// Exec runs a raw statement with PostgreSQL $n placeholders. query must be
// developer-written text; pass every value in args.
func Exec(ctx context.Context, query string, args ...any) (sql.Result, error) {
	if query == "" {
		return nil, plan.Fail(ErrInvalidQuery, "", "", "empty statement")
	}
	return plan.Exec(ctx, plan.Stmt{SQL: query, Args: args})
}

// Select runs a raw query and stores every row in *dest, a pointer to a slice
// of structs or scalars. A struct field maps to the column named by its db tag
// or by the snake_case of its name; every result column needs a field, while
// fields the query does not return stay zero. An empty result stores a
// non-nil empty slice. On error *dest is left unchanged.
func Select(ctx context.Context, dest any, query string, args ...any) error {
	if query == "" {
		return plan.Fail(ErrInvalidQuery, "", "", "empty statement")
	}
	slice, d, err := sliceDest(dest)
	if err != nil {
		return err
	}
	rows, err := plan.Select(ctx, plan.Stmt{SQL: query, Args: args}, d, false, 0)
	if err != nil {
		return err
	}
	slice.Set(rows)
	return nil
}

// SelectOne runs a raw query and stores its first row in *dest. Without rows
// it returns an error matching ErrNotFound and sql.ErrNoRows. Further rows
// are ignored, so order the query for a deterministic choice.
func SelectOne(ctx context.Context, dest any, query string, args ...any) error {
	if query == "" {
		return plan.Fail(ErrInvalidQuery, "", "", "empty statement")
	}
	elem, d, err := elemDest(dest)
	if err != nil {
		return err
	}
	rows, err := plan.Select(ctx, plan.Stmt{SQL: query, Args: args}, d, false, 1)
	if err != nil {
		return err
	}
	if err := plan.One(rows); err != nil {
		return err
	}
	elem.Set(rows.Index(0))
	return nil
}

// sliceDest checks that dest is a non-nil *[]R and describes R.
func sliceDest(dest any) (reflect.Value, *plan.Desc, error) {
	v := reflect.ValueOf(dest)
	if v.Kind() != reflect.Pointer || v.IsNil() || v.Elem().Kind() != reflect.Slice {
		return reflect.Value{}, nil, plan.Fail(ErrInvalidQuery, "scan", "", "the destination must be a non-nil pointer to a slice")
	}
	d, err := plan.Describe(v.Type().Elem().Elem())
	return v.Elem(), d, err
}

// elemDest checks that dest is a non-nil *R and describes R.
func elemDest(dest any) (reflect.Value, *plan.Desc, error) {
	v := reflect.ValueOf(dest)
	if v.Kind() != reflect.Pointer || v.IsNil() {
		return reflect.Value{}, nil, plan.Fail(ErrInvalidQuery, "scan", "", "the destination must be a non-nil pointer")
	}
	d, err := plan.Describe(v.Type().Elem())
	return v.Elem(), d, err
}
