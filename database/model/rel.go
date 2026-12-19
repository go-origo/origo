package model

import (
	"context"
	"reflect"
	"slices"

	db "github.com/go-origo/origo/database"
	"github.com/go-origo/origo/database/internal/plan"
	"github.com/go-origo/origo/internal/dbmeta"
)

func eagerReqs(paths []string) []plan.EagerReq {
	reqs := make([]plan.EagerReq, len(paths))
	for i, p := range paths {
		reqs[i] = plan.EagerReq{Path: p}
	}
	return reqs
}

// Load loads relationships by dot path into *m, replacing what they held.
func Load[T any](ctx context.Context, m *T, paths ...string) error {
	if m == nil {
		return &db.Error{Kind: db.ErrInvalidQuery, Clause: "with", Detail: "nil record"}
	}
	one := []T{*m}
	if err := LoadMany(ctx, one, paths...); err != nil {
		return err
	}
	*m = one[0]
	return nil
}

// LoadMissing loads, at every level of each path, the relationships of *m
// that are still nil, and descends into those already loaded. Every path is
// checked first. A plain struct cannot tell a missing singular relationship
// from an unloaded one, so a nil belongs_to or has_one is loaded again.
// Records already loaded are filled in place: on error they may hold some
// of the nested relationships, while the first level of *m is unchanged.
func LoadMissing[T any](ctx context.Context, m *T, paths ...string) error {
	d, err := describe[T]()
	if err != nil {
		return err
	}
	if m == nil {
		return &db.Error{Kind: db.ErrInvalidQuery, Model: d.Name, Clause: "with", Detail: "nil record"}
	}
	tree, err := plan.EagerTree(d, eagerReqs(paths))
	if err != nil {
		return err
	}
	one := []T{*m}
	if err := plan.LoadMissing(ctx, d, []reflect.Value{reflect.ValueOf(one).Index(0)}, tree); err != nil {
		return err
	}
	*m = one[0]
	return nil
}

// LoadMany loads relationships by dot path into every record of records,
// one query per relationship and key batch. On error records are unchanged.
func LoadMany[T any](ctx context.Context, records []T, paths ...string) error {
	d, err := describe[T]()
	if err != nil {
		return err
	}
	tree, err := plan.EagerTree(d, eagerReqs(paths))
	if err != nil {
		return err
	}
	work := slices.Clone(records)
	if err := load(ctx, d, reflect.ValueOf(work), tree); err != nil {
		return err
	}
	copy(records, work)
	return nil
}

// edgeOf resolves relationship name of d for a write, checking its kind.
func edgeOf(d *plan.Desc, name string, kinds ...dbmeta.EdgeKind) (plan.Rel, error) {
	rel, err := d.Relation(name)
	if err != nil {
		return plan.Rel{}, err
	}
	if !slices.Contains(kinds, rel.Edge.Kind) {
		return plan.Rel{}, invalid(d, "relationship", name, "the operation does not apply to this kind of relationship")
	}
	return rel, nil
}

// Associate points the belongs_to relationship rel of *m at *owner in
// memory: it sets the foreign key and the pointer field. Save or Update
// writes the key.
func Associate[T, O any](m *T, rel string, owner *O) error {
	d, err := describe[T]()
	if err != nil {
		return err
	}
	if m == nil || owner == nil {
		return invalid(d, "associate", rel, "nil record")
	}
	r, err := edgeOf(d, rel, dbmeta.BelongsTo)
	if err != nil {
		return err
	}
	if r.Target.Type != reflect.TypeFor[O]() {
		return invalid(d, "associate", rel, "the owner is not a "+r.Target.Name)
	}
	ov := reflect.ValueOf(owner).Elem()
	oi, _ := r.Target.Lookup(r.ChildKey)
	okv := ov.FieldByIndex(r.Target.Columns[oi].Path)
	okt := okv.Type()
	if okt.Kind() == reflect.Pointer {
		okt = okt.Elem() // a nullable owner key
	}
	k, err := convertKey(r.Target, r.ChildKey, okt, okv)
	if err != nil {
		return err
	}
	rv := reflect.ValueOf(m).Elem()
	fi, _ := d.Lookup(r.ParentKey)
	if err := assign(d, d.Columns[fi], rv.FieldByIndex(d.Columns[fi].Path), k); err != nil {
		return err
	}
	rv.FieldByIndex(r.Edge.Path).Set(reflect.ValueOf(owner))
	return nil
}

// parentKey returns the key of the persisted parent *m for relationship r.
func parentKey(d *plan.Desc, r plan.Rel, rv reflect.Value) (any, error) {
	i, _ := d.Lookup(r.ParentKey)
	col := d.Columns[i]
	fv := rv.FieldByIndex(col.Path)
	t := fv.Type()
	if t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	k, err := convertKey(d, col.Name, t, fv)
	if err != nil {
		return nil, invalid(d, "relationship", r.Edge.Name, "the parent is not persisted: zero or missing key")
	}
	return k, nil
}

// CreateRelated creates *child as a record related to the persisted *m
// through rel: for has_one and has_many it sets the child's foreign key and
// creates it; for belongs_to_many it creates the child and attaches it, in
// one transaction. The parent's relationship field is not changed.
func CreateRelated[T, C any](ctx context.Context, m *T, rel string, child *C) error {
	d, err := describe[T]()
	if err != nil {
		return err
	}
	if m == nil || child == nil {
		return invalid(d, "create related", rel, "nil record")
	}
	r, err := edgeOf(d, rel, dbmeta.HasOne, dbmeta.HasMany, dbmeta.BelongsToMany)
	if err != nil {
		return err
	}
	if r.Target.Type != reflect.TypeFor[C]() {
		return invalid(d, "create related", rel, "the child is not a "+r.Target.Name)
	}
	k, err := parentKey(d, r, reflect.ValueOf(m).Elem())
	if err != nil {
		return err
	}
	if r.Edge.Kind != dbmeta.BelongsToMany {
		tmp := *child
		cv := reflect.ValueOf(&tmp).Elem()
		ci, _ := r.Target.Lookup(r.ChildKey)
		if err := assign(r.Target, r.Target.Columns[ci], cv.FieldByIndex(r.Target.Columns[ci].Path), k); err != nil {
			return err
		}
		if err := Create(ctx, &tmp); err != nil {
			return err
		}
		*child = tmp
		return nil
	}
	tmp := *child
	err = db.Transaction(ctx, func(ctx context.Context) error {
		if err := Create(ctx, &tmp); err != nil {
			return err
		}
		ck, err := key(r.Target, reflect.ValueOf(&tmp).Elem())
		if err != nil {
			return err
		}
		return attach(ctx, r, k, []any{ck})
	})
	if err != nil {
		return err
	}
	*child = tmp
	return nil
}

// pivotKeys converts ids to the related key type, dropping duplicates.
func pivotKeys[K any](r plan.Rel, ids []K) ([]any, error) {
	out := make([]any, 0, len(ids))
	seen := map[any]bool{}
	for _, id := range ids {
		k, err := keyValue(r.Target, reflect.ValueOf(id))
		if err != nil {
			return nil, err
		}
		if !seen[k] {
			seen[k] = true
			out = append(out, k)
		}
	}
	return out, nil
}

func pivotOp[T, K any](m *T, rel string, ids []K) (*plan.Desc, plan.Rel, any, []any, error) {
	d, err := describe[T]()
	if err != nil {
		return nil, plan.Rel{}, nil, nil, err
	}
	if m == nil {
		return nil, plan.Rel{}, nil, nil, invalid(d, "pivot", rel, "nil record")
	}
	r, err := edgeOf(d, rel, dbmeta.BelongsToMany)
	if err != nil {
		return nil, plan.Rel{}, nil, nil, err
	}
	k, err := parentKey(d, r, reflect.ValueOf(m).Elem())
	if err != nil {
		return nil, plan.Rel{}, nil, nil, err
	}
	keys, err := pivotKeys(r, ids)
	if err != nil {
		return nil, plan.Rel{}, nil, nil, err
	}
	return d, r, k, keys, nil
}

// attach inserts pivot rows, skipping pairs that exist (the pivot needs a
// unique constraint on the pair).
func attach(ctx context.Context, r plan.Rel, owner any, ids []any) error {
	// Two parameters a row.
	for chunk := range slices.Chunk(ids, plan.DialectOf(ctx).MaxParams()/2) {
		rows := make([][]any, len(chunk))
		for i, id := range chunk {
			rows[i] = []any{owner, id}
		}
		st, err := plan.Table(r.Pivot).InsertRows(plan.Insert{Cols: []string{r.PivotOwner, r.PivotRelated}, Rows: rows, DoNothing: true})
		if err != nil {
			return err
		}
		if _, err := plan.Exec(ctx, st); err != nil {
			return err
		}
	}
	return nil
}

func detach(ctx context.Context, r plan.Rel, owner any, ids []any) error {
	// The owner takes one parameter.
	for chunk := range slices.Chunk(ids, plan.DialectOf(ctx).MaxParams()-1) {
		st, err := plan.Table(r.Pivot).Where(plan.Compare(plan.OpEq, r.PivotOwner, owner), plan.List(plan.OpIn, r.PivotRelated, slices.Clone(chunk))).DeleteStmt()
		if err != nil {
			return err
		}
		if _, err := plan.Exec(ctx, st); err != nil {
			return err
		}
	}
	return nil
}

// invalidate clears the loaded collection of rel, now stale.
func invalidate(m any, r plan.Rel) {
	reflect.ValueOf(m).Elem().FieldByIndex(r.Edge.Path).SetZero()
}

// Attach adds pivot rows linking the persisted *m to the related keys ids
// through the belongs_to_many relationship rel; pairs that exist are kept.
// The pivot table needs a unique constraint on the pair. No ids is a no-op.
// The relationship field of *m is cleared, since it is stale.
func Attach[T, K any](ctx context.Context, m *T, rel string, ids ...K) error {
	_, r, owner, keys, err := pivotOp(m, rel, ids)
	if err != nil || len(keys) == 0 {
		return err
	}
	if err := attach(ctx, r, owner, keys); err != nil {
		return err
	}
	invalidate(m, r)
	return nil
}

// Detach removes the pivot rows linking *m to ids. No ids is a no-op;
// use Sync with no ids to remove every link.
func Detach[T, K any](ctx context.Context, m *T, rel string, ids ...K) error {
	_, r, owner, keys, err := pivotOp(m, rel, ids)
	if err != nil || len(keys) == 0 {
		return err
	}
	if err := detach(ctx, r, owner, keys); err != nil {
		return err
	}
	invalidate(m, r)
	return nil
}

// Sync makes ids the exact set of keys *m links to through rel, in one
// transaction that locks the parent row so concurrent Syncs of it
// serialize. Sync with no ids removes every link.
func Sync[T, K any](ctx context.Context, m *T, rel string, ids ...K) error {
	d, r, owner, keys, err := pivotOp(m, rel, ids)
	if err != nil {
		return err
	}
	relT := r.Target.Type.FieldByIndex(r.Target.Columns[r.Target.PK].Path).Type
	err = db.Transaction(ctx, func(ctx context.Context) error {
		lock := plan.ForModel(d, nil).Where(plan.Compare(plan.OpEq, d.Columns[d.PK].Name, owner)).Lock(plan.LockUpdate)
		if d.SoftDelete >= 0 {
			lock = lock.Trashed(plan.WithTrashed)
		}
		st, err := lock.SelectStmt(plan.First)
		if err != nil {
			return err
		}
		rows, err := plan.Select(ctx, st, d, true, 1)
		if err != nil {
			return err
		}
		if err := plan.One(rows); err != nil {
			return err
		}
		cur, err := plan.Describe(relT)
		if err != nil {
			return err
		}
		st, err = plan.Table(r.Pivot).Select(r.PivotRelated).Where(plan.Compare(plan.OpEq, r.PivotOwner, owner)).SelectStmt(plan.All)
		if err != nil {
			return err
		}
		existing, err := plan.Select(ctx, st, cur, false, 0)
		if err != nil {
			return err
		}
		have := map[any]bool{}
		for i := range existing.Len() {
			have[existing.Index(i).Interface()] = true
		}
		want := map[any]bool{}
		var add []any
		for _, k := range keys {
			want[k] = true
			if !have[k] {
				add = append(add, k)
			}
		}
		var remove []any
		for i := range existing.Len() {
			if k := existing.Index(i).Interface(); !want[k] {
				remove = append(remove, k)
			}
		}
		if len(remove) > 0 {
			if err := detach(ctx, r, owner, remove); err != nil {
				return err
			}
		}
		if len(add) > 0 {
			return attach(ctx, r, owner, add)
		}
		return nil
	})
	if err != nil {
		return err
	}
	invalidate(m, r)
	return nil
}
