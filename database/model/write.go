package model

import (
	"context"
	"database/sql"
	"errors"
	"maps"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/go-origo/origo/core"
	db "github.com/go-origo/origo/database"
	"github.com/go-origo/origo/database/internal/plan"
	"github.com/go-origo/origo/internal/dbmeta"
)

func now(ctx context.Context) time.Time { return plan.Now(ctx) }

func invalid(d *plan.Desc, clause, name, detail string) error {
	return &db.Error{Kind: db.ErrInvalidQuery, Model: d.Name, Clause: clause, Name: name, Detail: detail}
}

// Find returns the record of T whose primary key is id, or an error matching
// db.ErrNotFound. id must convert to the key's type without loss.
func Find[T, K any](ctx context.Context, id K) (T, error) {
	var zero T
	d, err := describe[T]()
	if err != nil {
		return zero, err
	}
	key, err := keyValue(d, reflect.ValueOf(id))
	if err != nil {
		return zero, err
	}
	pk := d.Columns[d.PK].Name
	return Builder[T]{q: plan.ForModel(d, nil).Where(plan.Compare(plan.OpEq, pk, key))}.First(ctx)
}

// FindMany returns the distinct records of T with the given keys, in the
// order of their first request; missing keys are omitted. No keys return an
// empty slice without SQL. Name K for a call without keys:
// FindMany[Post, int64](ctx).
func FindMany[T, K any](ctx context.Context, ids ...K) ([]T, error) {
	d, err := describe[T]()
	if err != nil {
		return nil, err
	}
	keys := make([]any, 0, len(ids))
	seen := make(map[any]bool, len(ids))
	for _, id := range ids {
		k, err := keyValue(d, reflect.ValueOf(id))
		if err != nil {
			return nil, err
		}
		if !seen[k] {
			seen[k] = true
			keys = append(keys, k)
		}
	}
	out := []T{}
	if len(keys) == 0 {
		return out, nil
	}
	pk := d.Columns[d.PK]
	byKeys := func(keys []any) plan.Query {
		return plan.ForModel(d, nil).Where(plan.List(plan.OpIn, pk.Name, keys))
	}
	// The keys of a batch share the dialect's parameter limit with the rest
	// of the query, such as a soft-delete or global scope.
	probe, err := byKeys(keys[:1]).SelectStmt(plan.All)
	if err != nil {
		return nil, err
	}
	batch := plan.DialectOf(ctx).MaxParams() - (len(probe.Args) - 1)
	if batch < 1 {
		return nil, &db.Error{Kind: db.ErrInvalidQuery, Model: d.Name, Clause: "find", Detail: "the query has too many parameters"}
	}
	found := make(map[any]T, len(keys))
	for chunk := range slices.Chunk(keys, batch) {
		rows, err := Builder[T]{q: byKeys(slices.Clone(chunk))}.Get(ctx)
		if err != nil {
			return nil, err
		}
		for _, r := range rows {
			found[reflect.ValueOf(&r).Elem().FieldByIndex(pk.Path).Interface()] = r
		}
	}
	for _, k := range keys {
		if r, ok := found[k]; ok {
			out = append(out, r)
		}
	}
	return out, nil
}

// keyValue converts v to the type of d's primary key, refusing lossy
// conversions and zero keys.
func keyValue(d *plan.Desc, v reflect.Value) (any, error) {
	col := d.Columns[d.PK]
	t := d.Type.FieldByIndex(col.Path).Type
	if t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	return convertKey(d, col.Name, t, v)
}

func convertKey(d *plan.Desc, name string, t reflect.Type, v reflect.Value) (any, error) {
	if v.IsValid() && v.Kind() == reflect.Pointer && !v.IsNil() {
		v = v.Elem()
	}
	out, ok := convert(t, v)
	switch {
	case !ok:
		return nil, invalid(d, "key", name, "the key has the wrong type or is out of range")
	case out.IsZero():
		return nil, invalid(d, "key", name, "zero key")
	}
	return out.Interface(), nil
}

func isInt(k reflect.Kind) bool { return k >= reflect.Int && k <= reflect.Int64 }

func isUint(k reflect.Kind) bool { return k >= reflect.Uint && k <= reflect.Uint64 }

// convert converts v to t without loss: same type, integers in range, or
// strings to string kinds.
func convert(t reflect.Type, v reflect.Value) (reflect.Value, bool) {
	if !v.IsValid() {
		return reflect.Value{}, false
	}
	if v.Type() == t {
		return v, true
	}
	out := reflect.New(t).Elem()
	switch {
	case isInt(v.Kind()) && isInt(t.Kind()):
		n := v.Int()
		if out.OverflowInt(n) {
			return reflect.Value{}, false
		}
		out.SetInt(n)
	case isUint(v.Kind()) && isInt(t.Kind()):
		n := v.Uint()
		if n >= 1<<63 || out.OverflowInt(int64(n)) { //nolint:gosec // G115: n < 1<<63 is checked first
			return reflect.Value{}, false
		}
		out.SetInt(int64(n)) //nolint:gosec // G115: checked above
	case isInt(v.Kind()) && isUint(t.Kind()):
		n := v.Int()
		if n < 0 || out.OverflowUint(uint64(n)) {
			return reflect.Value{}, false
		}
		out.SetUint(uint64(n))
	case v.Kind() == reflect.String && t.Kind() == reflect.String:
		out.SetString(v.String())
	case v.Type().AssignableTo(t):
		out.Set(v)
	default:
		return reflect.Value{}, false
	}
	return out, true
}

// plainType is the type of the plain value of ft, the type of an encrypted
// column.
func plainType(ft reflect.Type) reflect.Type {
	if ft.Kind() == reflect.Pointer {
		ft = ft.Elem()
	}
	f, _ := ft.FieldByName("Value")
	return f.Type
}

// encrypted returns v as the type ft of an encrypted column when v is the plain
// value, or for a nullable column a pointer to it. Anything else comes back as it
// is, for assign to accept or refuse.
func encrypted(ft reflect.Type, v any) any {
	t, plain, rv := ft, plainType(ft), reflect.ValueOf(v)
	if ft.Kind() == reflect.Pointer {
		t = ft.Elem()
		if rv.Type() == reflect.PointerTo(plain) {
			if rv.IsNil() {
				return reflect.Zero(ft).Interface()
			}
			rv = rv.Elem()
		}
	}
	if rv.Type() == t || rv.Type() == ft {
		return v
	}
	p, ok := convert(plain, rv)
	if !ok {
		return v
	}
	out := reflect.New(t).Elem()
	out.FieldByName("Value").Set(p)
	return out.Interface()
}

// assign stores v in field fv of column col, converting without loss. A nil
// v clears a nullable field, and an encrypted column takes the plain value.
func assign(d *plan.Desc, col dbmeta.Column, fv reflect.Value, v any) error {
	if v == nil {
		if fv.Kind() == reflect.Pointer || fv.Kind() == reflect.Map || fv.Kind() == reflect.Slice || col.Role == dbmeta.RoleDeletedAt {
			fv.SetZero()
			return nil
		}
		return invalid(d, "value", col.Name, "nil for a column that is not nullable")
	}
	if col.Encrypted {
		v = encrypted(fv.Type(), v)
	}
	rv := reflect.ValueOf(v)
	if fv.Kind() == reflect.Pointer && rv.Kind() != reflect.Pointer {
		out, ok := convert(fv.Type().Elem(), rv)
		if !ok {
			return invalid(d, "value", col.Name, "the value does not fit the field type "+fv.Type().String())
		}
		p := reflect.New(fv.Type().Elem())
		p.Elem().Set(out)
		fv.Set(p)
		return nil
	}
	out, ok := convert(fv.Type(), rv)
	if !ok {
		return invalid(d, "value", col.Name, "the value does not fit the field type "+fv.Type().String())
	}
	fv.Set(out)
	return nil
}

// columnValue returns what a write binds for a column.
func columnValue(col dbmeta.Column, fv reflect.Value) (any, error) {
	v := fv.Interface()
	if col.JSON {
		return plan.JSONValue(v)
	}
	return v, nil
}

func setTime(fv reflect.Value, t time.Time) {
	if fv.Kind() == reflect.Pointer {
		fv.Set(reflect.ValueOf(&t))
	} else {
		fv.Set(reflect.ValueOf(t))
	}
}

// hooks calls the hook h of m when d declares it.
func hook(ctx context.Context, d *plan.Desc, h dbmeta.Hook, m any) error {
	if d.Hooks&h == 0 {
		return nil
	}
	switch h {
	case dbmeta.BeforeCreate:
		return m.(interface{ BeforeCreate(context.Context) error }).BeforeCreate(ctx)
	case dbmeta.AfterCreate:
		return m.(interface{ AfterCreate(context.Context) error }).AfterCreate(ctx)
	case dbmeta.BeforeUpdate:
		return m.(interface{ BeforeUpdate(context.Context) error }).BeforeUpdate(ctx)
	case dbmeta.AfterUpdate:
		return m.(interface{ AfterUpdate(context.Context) error }).AfterUpdate(ctx)
	case dbmeta.BeforeDelete:
		return m.(interface{ BeforeDelete(context.Context) error }).BeforeDelete(ctx)
	default:
		return m.(interface{ AfterDelete(context.Context) error }).AfterDelete(ctx)
	}
}

// atomic runs fn in a transaction (a savepoint inside one) when d declares
// a hook of mask, so hooks and the statement commit or roll back together.
// Without hooks a single statement needs no transaction.
func atomic(ctx context.Context, d *plan.Desc, mask dbmeta.Hook, fn func(context.Context) error) error {
	if d.Hooks&mask == 0 {
		return fn(ctx)
	}
	return db.Transaction(ctx, fn)
}

// returning runs a write with RETURNING and scans its one row into dst.
func returning[T any](ctx context.Context, st plan.Stmt, d *plan.Desc, dst *T) error {
	return plan.RunQuery(ctx, st, func(rows *sql.Rows) error {
		if !rows.Next() {
			if err := rows.Err(); err != nil {
				return err
			}
			return &db.Error{Kind: db.ErrNotFound, Model: d.Name}
		}
		return plan.ScanInto(ctx, rows, d, reflect.ValueOf(dst).Elem())
	})
}

// insertRow returns the sorted columns and values Create writes for rv,
// filling zero timestamps with t.
func insertRow(d *plan.Desc, rv reflect.Value, t time.Time) (map[string]any, error) {
	values := make(map[string]any, len(d.Columns))
	for _, col := range d.Columns {
		fv := rv.FieldByIndex(col.Path)
		if fv.IsZero() {
			switch col.Role {
			case dbmeta.RoleCreatedAt, dbmeta.RoleUpdatedAt:
				setTime(fv, t)
			case dbmeta.RoleDeletedAt:
				continue
			default:
				if col.AutoID || col.Default {
					continue
				}
			}
		}
		v, err := columnValue(col, fv)
		if err != nil {
			return nil, err
		}
		values[col.Name] = v
	}
	return values, nil
}

// written tells plan.Written of the write of records, see there.
func written[T any](ctx context.Context, d *plan.Desc, columns []string, records ...*T) {
	if plan.Written == nil {
		return
	}
	keys := make([]any, 0, len(records))
	for _, m := range records {
		if k, err := key(d, reflect.ValueOf(m).Elem()); err == nil {
			keys = append(keys, k)
		}
	}
	plan.Written(ctx, d, keys, columns)
}

func nilRecord(d *plan.Desc, clause string) error { return invalid(d, clause, "", "nil record") }

// Create inserts *m and refreshes it from the row the database returns, so
// generated keys and defaults are set. A zero integer ID is generated by the
// database; zero db:",default" fields are left to it; zero CreatedAt and
// UpdatedAt get the current time. Related records are not written. On error
// *m is unchanged.
func Create[T any](ctx context.Context, m *T) error {
	d, err := describe[T]()
	if err != nil {
		return err
	}
	if m == nil {
		return nilRecord(d, "insert")
	}
	tmp := *m
	err = atomic(ctx, d, dbmeta.BeforeCreate|dbmeta.AfterCreate, func(ctx context.Context) error {
		return create(ctx, d, &tmp, plan.Insert{}, true)
	})
	if err != nil {
		return err
	}
	*m = tmp
	written(ctx, d, nil, m)
	return nil
}

// create runs the hooks and the INSERT of tmp, with conflict handling from
// in. It returns errLostRace when ON CONFLICT DO NOTHING skipped the row, so
// a db.ErrNotFound from a hook is never taken for a lost race.
func create[T any](ctx context.Context, d *plan.Desc, tmp *T, in plan.Insert, hooks bool) error {
	if !hooks {
		d = noHooks(d)
	}
	if err := hook(ctx, d, dbmeta.BeforeCreate, tmp); err != nil {
		return err
	}
	values, err := insertRow(d, reflect.ValueOf(tmp).Elem(), now(ctx))
	if err != nil {
		return err
	}
	q := plan.ForModel(d, nil)
	keys, err := q.SortedKeys("insert", values)
	if err != nil {
		return err
	}
	in.Cols, in.Rows, in.Returning = keys, [][]any{rowOf(keys, values)}, true
	st, err := q.InsertRows(in)
	if err != nil {
		return err
	}
	if err := returning(ctx, st, d, tmp); err != nil {
		if len(in.Conflict) > 0 && len(in.Update) == 0 && isNotFound(err) {
			return errLostRace
		}
		return err
	}
	return hook(ctx, d, dbmeta.AfterCreate, tmp)
}

// noHooks returns d without hooks, for writes that run none.
func noHooks(d *plan.Desc) *plan.Desc {
	m := *d.Model
	m.Hooks = 0
	c := *d
	c.Model = &m
	return &c
}

func rowOf(keys []string, values map[string]any) []any {
	row := make([]any, len(keys))
	for i, k := range keys {
		row[i] = values[k]
	}
	return row
}

// CreateMany creates records in order, each with Create's refresh and
// hooks, in one transaction, and updates the slice in place. On error the
// slice is unchanged.
func CreateMany[T any](ctx context.Context, records []T) error {
	d, err := describe[T]()
	if err != nil {
		return err
	}
	if len(records) == 0 {
		return nil
	}
	tmp := slices.Clone(records)
	// ponytail: one INSERT ... RETURNING per record; a multi-row form needs
	// proof that generated keys come back in input order.
	err = db.Transaction(ctx, func(ctx context.Context) error {
		for i := range tmp {
			if err := create(ctx, d, &tmp[i], plan.Insert{}, true); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	copy(records, tmp)
	created := make([]*T, len(records))
	for i := range records {
		created[i] = &records[i]
	}
	written(ctx, d, nil, created...)
	return nil
}

// InsertMany inserts records with multi-row INSERTs and no RETURNING,
// hooks or relationships: the fast path for fixtures and imports. Records
// are grouped by the columns they write, so zero generated keys and
// defaults are still left to the database; the records are not refreshed.
func InsertMany[T any](ctx context.Context, records []T) error {
	d, err := describe[T]()
	if err != nil {
		return err
	}
	if len(records) == 0 {
		return nil
	}
	t := now(ctx)
	q := plan.ForModel(d, nil)
	type group struct {
		keys []string
		rows [][]any
	}
	var groups []*group
	byMask := map[string]*group{}
	for i := range records {
		rec := records[i] // timestamps are filled on a copy
		values, err := insertRow(d, reflect.ValueOf(&rec).Elem(), t)
		if err != nil {
			return err
		}
		keys, err := q.SortedKeys("insert", values)
		if err != nil {
			return err
		}
		mask := strings.Join(keys, ",")
		g := byMask[mask]
		if g == nil {
			g = &group{keys: keys}
			byMask[mask] = g
			groups = append(groups, g)
		}
		g.rows = append(g.rows, rowOf(keys, values))
	}
	limit := plan.DialectOf(ctx).MaxParams()
	return db.Transaction(ctx, func(ctx context.Context) error {
		for _, g := range groups {
			per := max(1, limit/len(g.keys))
			for rows := range slices.Chunk(g.rows, per) {
				st, err := q.InsertRows(plan.Insert{Cols: g.keys, Rows: rows})
				if err != nil {
					return err
				}
				if _, err := plan.Exec(ctx, st); err != nil {
					return err
				}
			}
		}
		return nil
	})
}

// key returns the primary key of rv, checked non-zero.
func key(d *plan.Desc, rv reflect.Value) (any, error) {
	return keyValue(d, rv.FieldByIndex(d.Columns[d.PK].Path))
}

// byKey is the query of the record of key, soft-deleted or not.
func byKey(d *plan.Desc, key any) plan.Query {
	q := plan.ForModel(d, nil).Where(plan.Compare(plan.OpEq, d.Columns[d.PK].Name, key))
	if d.SoftDelete >= 0 {
		q = q.Trashed(plan.WithTrashed)
	}
	return q
}

// update applies set (column → value) to a copy of *m as the proposed
// state, runs BeforeUpdate, writes the set plus UpdatedAt and refreshes *m.
// The hook may change only the columns of the set, and UpdatedAt, which is
// then written as the hook left it.
func update[T any](ctx context.Context, d *plan.Desc, m *T, set map[string]any) error {
	if len(set) == 0 {
		return nil
	}
	tmp := *m
	rv := reflect.ValueOf(&tmp).Elem()
	k, err := key(d, rv)
	if err != nil {
		return err
	}
	for name, v := range set {
		i, ok := d.Lookup(name)
		if !ok {
			return plan.ForModel(d, nil).CheckColumn("update", name)
		}
		if err := writable(d, name); err != nil {
			return err
		}
		if err := assign(d, d.Columns[i], rv.FieldByIndex(d.Columns[i].Path), v); err != nil {
			return err
		}
	}
	var columns []string
	err = atomic(ctx, d, dbmeta.BeforeUpdate|dbmeta.AfterUpdate, func(ctx context.Context) error {
		before := tmp
		if err := hook(ctx, d, dbmeta.BeforeUpdate, &tmp); err != nil {
			return err
		}
		vals := make(map[string]any, len(set)+1)
		bv := reflect.ValueOf(&before).Elem()
		for _, col := range d.Columns {
			fv := rv.FieldByIndex(col.Path)
			if _, inSet := set[col.Name]; inSet {
				v, err := columnValue(col, fv)
				if err != nil {
					return err
				}
				vals[col.Name] = v
			} else if !reflect.DeepEqual(fv.Interface(), bv.FieldByIndex(col.Path).Interface()) {
				if col.Role != dbmeta.RoleUpdatedAt {
					return invalid(d, "update", col.Name, "BeforeUpdate changed a column outside the update")
				}
				// The hook chose UpdatedAt: write it instead of the clock.
				v, err := columnValue(col, fv)
				if err != nil {
					return err
				}
				vals[col.Name] = v
			}
		}
		touch(ctx, d, vals)
		columns = slices.Collect(maps.Keys(vals))
		st, err := byKey(d, k).UpdateStmt(vals, true)
		if err != nil {
			return err
		}
		if err := returning(ctx, st, d, &tmp); err != nil {
			return err
		}
		return hook(ctx, d, dbmeta.AfterUpdate, &tmp)
	})
	if err != nil {
		return err
	}
	// Only after the commit (or the savepoint's release): a failed COMMIT
	// leaves *m unchanged.
	*m = tmp
	written(ctx, d, columns, m)
	return nil
}

// Update writes values to the record *m identifies by its key, with the
// update hooks, and refreshes *m from the row. Keys must be columns of T
// other than the key, CreatedAt and DeletedAt; values must fit the fields
// without loss. UpdatedAt is set unless values or BeforeUpdate sets it. It
// fails with db.ErrNotFound when no row has the key, and leaves *m
// unchanged on error.
// Never pass a request map as values: choose the keys in code, or use Patch.
func Update[T any](ctx context.Context, m *T, values db.Values) error {
	d, err := describe[T]()
	if err != nil {
		return err
	}
	if m == nil {
		return nilRecord(d, "update")
	}
	if len(values) == 0 {
		return invalid(d, "update", "", "no values")
	}
	return update(ctx, d, m, maps.Clone(map[string]any(values)))
}

// Save writes every writable column of *m (all but the key, CreatedAt and
// DeletedAt) to its row, with the update hooks, and refreshes it. It never
// inserts: a missing row is db.ErrNotFound. Save only records read in full.
func Save[T any](ctx context.Context, m *T) error {
	d, err := describe[T]()
	if err != nil {
		return err
	}
	if m == nil {
		return nilRecord(d, "update")
	}
	rv := reflect.ValueOf(m).Elem()
	set := map[string]any{}
	for _, col := range d.Columns {
		if col.PK || col.Role == dbmeta.RoleCreatedAt || col.Role == dbmeta.RoleDeletedAt || col.Role == dbmeta.RoleUpdatedAt {
			continue
		}
		set[col.Name] = rv.FieldByIndex(col.Path).Interface()
	}
	if len(set) == 0 {
		return invalid(d, "update", "", "the model has no writable column")
	}
	return update(ctx, d, m, set)
}

// patchField is one Sometimes field of a patch struct.
type patchField struct {
	index  int
	column string
}

var patchPlans sync.Map // reflect.Type → []patchField or error

// patchPlan checks a patch type against d: exported core.Sometimes fields
// with an explicit db tag naming a writable column of the same type, or of
// its element type for a pointer column. An encrypted column takes its plain
// type too. Untagged fields are not written.
func patchPlan(d *plan.Desc, t reflect.Type) ([]patchField, error) {
	// Anonymous patch types can be made without bound (reflect.StructOf),
	// so like plan's descriptors only named ones are cached.
	if t.Name() == "" {
		return compilePatch(d, t)
	}
	type cacheKey struct{ model, patch reflect.Type }
	ck := cacheKey{d.Type, t}
	if v, ok := patchPlans.Load(ck); ok {
		if err, isErr := v.(error); isErr {
			return nil, err
		}
		return v.([]patchField), nil
	}
	fields, err := compilePatch(d, t)
	if err != nil {
		patchPlans.Store(ck, err)
		return nil, err
	}
	patchPlans.Store(ck, fields)
	return fields, nil
}

// patches reports whether a core.Sometimes[elem] patches a column of type ft.
func patches(elem, ft reflect.Type) bool {
	return elem == ft || ft.Kind() == reflect.Pointer && elem == ft.Elem()
}

// patchesPlain is patches for the plain value of an encrypted column.
func patchesPlain(elem, ft reflect.Type) bool {
	plain := plainType(ft)
	return elem == plain || ft.Kind() == reflect.Pointer && elem == reflect.PointerTo(plain)
}

func compilePatch(d *plan.Desc, t reflect.Type) ([]patchField, error) {
	if t.Kind() != reflect.Struct {
		return nil, invalid(d, "patch", t.String(), "a patch must be a struct of core.Sometimes fields")
	}
	var out []patchField
	seen := map[string]bool{}
	for i := range t.NumField() {
		sf := t.Field(i)
		tag, ok := sf.Tag.Lookup("db")
		if !ok {
			continue
		}
		elem, isSometimes := core.SometimesElem(sf.Type)
		switch {
		case !sf.IsExported():
			return nil, invalid(d, "patch", sf.Name, "a tagged patch field must be exported")
		case !isSometimes:
			return nil, invalid(d, "patch", sf.Name, "a tagged patch field must be a core.Sometimes")
		case !dbmeta.ValidIdent(tag):
			return nil, invalid(d, "patch", sf.Name, "the db tag must name one column")
		case seen[tag]:
			return nil, invalid(d, "patch", tag, "the column is patched twice")
		}
		seen[tag] = true
		ci, ok := d.Lookup(tag)
		if !ok {
			return nil, plan.ForModel(d, nil).CheckColumn("patch", tag)
		}
		if err := writable(d, tag); err != nil {
			return nil, err
		}
		ft := d.Type.FieldByIndex(d.Columns[ci].Path).Type
		if !patches(elem, ft) && (!d.Columns[ci].Encrypted || !patchesPlain(elem, ft)) {
			return nil, invalid(d, "patch", sf.Name, "the field type does not match column "+tag+" ("+ft.String()+")")
		}
		out = append(out, patchField{i, tag})
	}
	return out, nil
}

// Patch writes the present core.Sometimes fields of patch, a struct whose
// fields carry explicit db tags naming writable columns, to the record *m
// identifies, like Update. Absent fields keep their values; a present zero
// (false, 0, "") is written, and Sometimes[*T] writes NULL when present and
// nil. A patch with nothing present changes nothing: no SQL, no hooks, no
// UpdatedAt.
func Patch[T any](ctx context.Context, m *T, patch any) error {
	d, err := describe[T]()
	if err != nil {
		return err
	}
	if m == nil {
		return nilRecord(d, "update")
	}
	pv := reflect.ValueOf(patch)
	if pv.Kind() == reflect.Pointer && !pv.IsNil() {
		pv = pv.Elem()
	}
	if !pv.IsValid() {
		return invalid(d, "patch", "", "nil patch")
	}
	fields, err := patchPlan(d, pv.Type())
	if err != nil {
		return err
	}
	set := map[string]any{}
	for _, f := range fields {
		s := pv.Field(f.index)
		if s.FieldByName("Present").Bool() {
			v := s.FieldByName("Value")
			if v.Kind() == reflect.Pointer && v.IsNil() {
				set[f.column] = nil
			} else {
				set[f.column] = v.Interface()
			}
		}
	}
	return update(ctx, d, m, set)
}

// Increment adds amount to column of the record *m identifies in one
// atomic UPDATE, sets UpdatedAt and refreshes *m. It runs no hooks.
func Increment[T any](ctx context.Context, m *T, column string, amount int64) error {
	d, err := describe[T]()
	if err != nil {
		return err
	}
	if m == nil {
		return nilRecord(d, "update")
	}
	if err := writable(d, column); err != nil {
		return err
	}
	k, err := key(d, reflect.ValueOf(m).Elem())
	if err != nil {
		return err
	}
	extra := map[string]any{}
	touch(ctx, d, extra)
	st, err := byKey(d, k).IncrementStmt(column, amount, extra, true)
	if err != nil {
		return err
	}
	tmp := *m
	if err := returning(ctx, st, d, &tmp); err != nil {
		return err
	}
	*m = tmp
	written(ctx, d, append(slices.Collect(maps.Keys(extra)), column), m)
	return nil
}

// Decrement subtracts amount from column; see Increment.
func Decrement[T any](ctx context.Context, m *T, column string, amount int64) error {
	if amount == -amount && amount != 0 {
		return &db.Error{Kind: db.ErrInvalidQuery, Clause: "update", Name: column, Detail: "amount out of range"}
	}
	return Increment(ctx, m, column, -amount)
}

// Upsert inserts *m or, when a row with the same Conflict columns exists,
// overwrites its UpdateColumns (and UpdatedAt), in one statement, and
// refreshes *m from the row. Conflict must name a unique constraint. It
// runs no hooks, since the database decides between insert and update.
func Upsert[T any](ctx context.Context, m *T, opts ...db.UpsertOption) error {
	d, err := describe[T]()
	if err != nil {
		return err
	}
	if m == nil {
		return nilRecord(d, "upsert")
	}
	var conflict, set []string
	for _, o := range opts {
		upd, cols := o.Parts()
		target := &conflict
		if upd {
			target = &set
		}
		if len(*target) > 0 || len(cols) == 0 {
			return invalid(d, "upsert", "", "give one non-empty Conflict and one non-empty UpdateColumns")
		}
		*target = cols
	}
	if len(conflict) == 0 || len(set) == 0 {
		return invalid(d, "upsert", "", "give one non-empty Conflict and one non-empty UpdateColumns")
	}
	also := map[string]any{}
	for _, c := range set {
		if slices.Contains(conflict, c) {
			return invalid(d, "upsert", c, "a conflict column cannot be updated")
		}
		if err := writable(d, c); err != nil {
			return err
		}
	}
	for _, col := range d.Columns {
		if col.Role == dbmeta.RoleUpdatedAt && !slices.Contains(set, col.Name) {
			also[col.Name] = now(ctx)
		}
	}
	tmp := *m
	in := plan.Insert{Conflict: conflict, Update: set, Also: also}
	if err := create(ctx, d, &tmp, in, false); err != nil {
		return err
	}
	*m = tmp
	written(ctx, d, nil, m)
	return nil
}

// FirstOrCreate returns the record matching every column of match, or
// creates one from match and defaults and reports true. match must name the
// columns of a unique constraint: a concurrent creation is resolved by that
// constraint and the winner is read back. defaults must not repeat a match
// column. Create hooks run only for the creating call.
func FirstOrCreate[T any](ctx context.Context, match, defaults db.Values) (T, bool, error) {
	var zero T
	d, err := describe[T]()
	if err != nil {
		return zero, false, err
	}
	if len(match) == 0 {
		return zero, false, invalid(d, "first or create", "", "no match columns")
	}
	q := plan.ForModel(d, nil)
	cols, err := q.SortedKeys("first or create", match)
	if err != nil {
		return zero, false, err
	}
	conds := make([]plan.Predicate, len(cols))
	for i, c := range cols {
		conds[i] = plan.Compare(plan.OpEq, c, match[c])
	}
	find := Builder[T]{q: q.Where(conds...)}
	if err := find.q.Err(); err != nil {
		return zero, false, err
	}
	for k := range defaults {
		if _, dup := match[k]; dup {
			return zero, false, invalid(d, "first or create", k, "a column is both in match and defaults")
		}
	}
	if found, err := find.First(ctx); err == nil {
		return found, false, nil
	} else if !isNotFound(err) {
		return zero, false, err
	}
	tmp := new(T)
	rv := reflect.ValueOf(tmp).Elem()
	for name, v := range defaults {
		if err := setColumn(d, rv, name, v); err != nil {
			return zero, false, err
		}
	}
	for name, v := range match {
		if err := setColumn(d, rv, name, v); err != nil {
			return zero, false, err
		}
	}
	// errLostRace rolls back what BeforeCreate did: only the creating
	// call's hooks may take effect.
	err = atomic(ctx, d, dbmeta.BeforeCreate|dbmeta.AfterCreate, func(ctx context.Context) error {
		return create(ctx, d, tmp, plan.Insert{Conflict: cols}, true)
	})
	if errors.Is(err, errLostRace) {
		found, err := find.First(ctx)
		return found, false, err
	}
	if err != nil {
		return zero, false, err
	}
	written(ctx, d, nil, tmp)
	return *tmp, true, nil
}

// errLostRace rolls back a FirstOrCreate whose insert hit the row another
// call created.
var errLostRace = errors.New("model: first or create lost the race")

func isNotFound(err error) bool {
	return errors.Is(err, db.ErrNotFound)
}

func setColumn(d *plan.Desc, rv reflect.Value, name string, v any) error {
	i, ok := d.Lookup(name)
	if !ok {
		return plan.ForModel(d, nil).CheckColumn("value", name)
	}
	col := d.Columns[i]
	if col.JSON {
		fv := rv.FieldByIndex(col.Path)
		val := reflect.ValueOf(v)
		if !val.IsValid() || !val.Type().AssignableTo(fv.Type()) {
			return invalid(d, "value", name, "the value does not fit the field type "+fv.Type().String())
		}
		fv.Set(val)
		return nil
	}
	return assign(d, col, rv.FieldByIndex(col.Path), v)
}

// Delete deletes the record *m identifies, with the delete hooks: for a
// model with DeletedAt it sets it and refreshes *m, otherwise it removes
// the row. A missing (or already deleted) record is db.ErrNotFound.
func Delete[T any](ctx context.Context, m *T) error {
	d, err := describe[T]()
	if err != nil {
		return err
	}
	if d.SoftDelete < 0 {
		return forceDelete(ctx, d, m)
	}
	if m == nil {
		return nilRecord(d, "delete")
	}
	k, err := key(d, reflect.ValueOf(m).Elem())
	if err != nil {
		return err
	}
	tmp := *m
	err = atomic(ctx, d, dbmeta.BeforeDelete|dbmeta.AfterDelete, func(ctx context.Context) error {
		if err := hook(ctx, d, dbmeta.BeforeDelete, &tmp); err != nil {
			return err
		}
		q := plan.ForModel(d, nil).Where(plan.Compare(plan.OpEq, d.Columns[d.PK].Name, k))
		st, err := q.UpdateStmt(map[string]any{d.Columns[d.SoftDelete].Name: now(ctx)}, true)
		if err != nil {
			return err
		}
		if err := returning(ctx, st, d, &tmp); err != nil {
			return err
		}
		return hook(ctx, d, dbmeta.AfterDelete, &tmp)
	})
	if err != nil {
		return err
	}
	*m = tmp
	written(ctx, d, nil, m)
	return nil
}

// ForceDelete removes the row of the record *m identifies, soft-deleted or
// not, with the delete hooks. A missing row is db.ErrNotFound. On error *m
// is unchanged.
func ForceDelete[T any](ctx context.Context, m *T) error {
	d, err := describe[T]()
	if err != nil {
		return err
	}
	return forceDelete(ctx, d, m)
}

func forceDelete[T any](ctx context.Context, d *plan.Desc, m *T) error {
	if m == nil {
		return nilRecord(d, "delete")
	}
	k, err := key(d, reflect.ValueOf(m).Elem())
	if err != nil {
		return err
	}
	tmp := *m
	err = atomic(ctx, d, dbmeta.BeforeDelete|dbmeta.AfterDelete, func(ctx context.Context) error {
		if err := hook(ctx, d, dbmeta.BeforeDelete, &tmp); err != nil {
			return err
		}
		st, err := byKey(d, k).DeleteStmt()
		if err != nil {
			return err
		}
		n, err := plan.Affected(ctx, st)
		if err != nil {
			return err
		}
		if n == 0 {
			return &db.Error{Kind: db.ErrNotFound, Model: d.Name}
		}
		return hook(ctx, d, dbmeta.AfterDelete, &tmp)
	})
	if err != nil {
		return err
	}
	*m = tmp
	written(ctx, d, nil, m)
	return nil
}

// Restore clears DeletedAt of the soft-deleted record *m identifies and
// refreshes it. A record that is missing or not deleted is db.ErrNotFound.
func Restore[T any](ctx context.Context, m *T) error {
	d, err := describe[T]()
	if err != nil {
		return err
	}
	if m == nil {
		return nilRecord(d, "restore")
	}
	k, err := key(d, reflect.ValueOf(m).Elem())
	if err != nil {
		return err
	}
	q := plan.ForModel(d, nil).Trashed(plan.OnlyTrashed).Where(plan.Compare(plan.OpEq, d.Columns[d.PK].Name, k))
	if err := q.Err(); err != nil {
		return err
	}
	st, err := q.UpdateStmt(map[string]any{d.Columns[d.SoftDelete].Name: nil}, true)
	if err != nil {
		return err
	}
	tmp := *m
	if err := returning(ctx, st, d, &tmp); err != nil {
		return err
	}
	*m = tmp
	written(ctx, d, nil, m)
	return nil
}
