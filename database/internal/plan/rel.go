package plan

import (
	"context"
	"database/sql"
	"errors"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"github.com/go-origo/origo/internal/dbmeta"
)

// Rel is a relationship resolved against both models: how the related
// records of Parent are found.
type Rel struct {
	Edge   *dbmeta.Edge
	Target *Desc
	// Parent is the parent table and ParentKey its correlated column: the
	// foreign key of a belongs_to, otherwise the parent's key.
	Parent, ParentKey string
	// Child is a query on the target model; ChildKey its correlated column:
	// the owner key of a belongs_to, the foreign key of has_one and
	// has_many, the target key of belongs_to_many.
	Child    Query
	ChildKey string
	// Pivot is the pivot table of belongs_to_many, with the columns holding
	// the parent key and the target key.
	Pivot, PivotOwner, PivotRelated string
}

// Relation resolves the relationship called name.
func (d *Desc) Relation(name string) (Rel, error) {
	e, ok := d.Edge(name)
	if !ok {
		detail := ""
		if s := dbmeta.Suggest(name, d.EdgeNames()); s != "" {
			detail = "did you mean " + strconv.Quote(s) + "?"
		}
		return Rel{}, &Error{Kind: ErrUnknownRelation, Model: d.Name, Name: name, Detail: detail}
	}
	target, err := DescribeModel(d.targets[e.Target])
	if err != nil {
		return Rel{}, err
	}
	r := Rel{Edge: e, Target: target, Parent: d.Table, Child: ForModel(target, nil)}
	switch e.Kind {
	case dbmeta.BelongsTo:
		r.ParentKey, r.ChildKey = e.ForeignKey, e.OwnerKey
	case dbmeta.HasOne, dbmeta.HasMany:
		r.ParentKey, r.ChildKey = e.LocalKey, e.ForeignKey
	case dbmeta.BelongsToMany:
		r.ParentKey, r.ChildKey = d.Columns[d.PK].Name, target.Columns[target.PK].Name
		r.Pivot, r.PivotOwner, r.PivotRelated = e.Table, e.ForeignPivotKey, e.RelatedPivotKey
	}
	return r, nil
}

// MaxEagerDepth bounds the depth of an eager-loading path.
const MaxEagerDepth = 8

// EagerReq is one requested eager load: a dot path, optionally constrained.
type EagerReq struct {
	Path  string
	Query *Query
}

// EagerNode is a validated node of the eager-loading tree.
type EagerNode struct {
	Rel   Rel
	Query Query
	Kids  []*EagerNode
}

// EagerTree validates reqs against d and merges them into a tree, before any
// SQL runs. Each constrained query must be on the edge's target model.
func EagerTree(d *Desc, reqs []EagerReq) ([]*EagerNode, error) {
	var roots []*EagerNode
	constrained := map[string]bool{}
	for _, r := range reqs {
		segs := strings.Split(r.Path, ".")
		if len(segs) > MaxEagerDepth {
			return nil, &Error{Kind: ErrInvalidQuery, Model: d.Name, Clause: "with", Name: r.Path, Detail: "relationship path deeper than " + strconv.Itoa(MaxEagerDepth)}
		}
		cur, level := d, &roots
		for i, s := range segs {
			if !dbmeta.ValidIdent(s) {
				return nil, &Error{Kind: ErrInvalidIdentifier, Model: d.Name, Clause: "with", Name: r.Path}
			}
			var n *EagerNode
			for _, k := range *level {
				if k.Rel.Edge.Name == s {
					n = k
				}
			}
			if n == nil {
				rel, err := cur.Relation(s)
				if err != nil {
					if e, ok := errors.AsType[*Error](err); ok && errors.Is(e.Kind, ErrUnknownRelation) {
						c := *e
						c.Clause, c.Name = "with", strings.Join(segs[:i+1], ".")
						return nil, &c
					}
					return nil, err
				}
				n = &EagerNode{Rel: rel, Query: rel.Child}
				*level = append(*level, n)
			}
			if i == len(segs)-1 && r.Query != nil {
				prefix := strings.Join(segs, ".")
				if constrained[prefix] {
					return nil, &Error{Kind: ErrInvalidQuery, Model: d.Name, Clause: "with", Name: prefix, Detail: "the path is constrained twice"}
				}
				q := *r.Query
				if q.err != nil {
					return nil, q.err
				}
				// Checked here, not only in eagerStmt, so a bad filter fails
				// before the parent SELECT, with no parents and in Count/Exists.
				if err := q.readable(); err != nil {
					return nil, err
				}
				if q.model == nil || q.model.Type != n.Rel.Target.Type {
					return nil, &Error{Kind: ErrInvalidQuery, Model: d.Name, Clause: "with", Name: prefix, Detail: "the query is not on the related model " + n.Rel.Target.Name}
				}
				if q.RawOrdered() {
					return nil, &Error{Kind: ErrUnsupported, Model: d.Name, Clause: "with", Name: prefix, Detail: "an eager load cannot order by a raw expression"}
				}
				if q.hasOffset || q.lock != lockNone || q.skipLocked {
					return nil, &Error{Kind: ErrUnsupported, Model: d.Name, Clause: "with", Name: prefix, Detail: "an eager load cannot use offset or locks"}
				}
				if q.hasLimit && n.Rel.Edge.Kind == dbmeta.BelongsTo {
					return nil, &Error{Kind: ErrInvalidQuery, Model: d.Name, Clause: "with", Name: prefix, Detail: "a belongs_to load cannot be limited"}
				}
				constrained[prefix] = true
				n.Query = q
			}
			cur, level = n.Rel.Target, &n.Kids
		}
	}
	return roots, nil
}

// MaxBatch caps the keys of one eager query below the parameter limit.
var MaxBatch = maxParams

// eagerStmt compiles the query of the records related to keys.
func eagerStmt(n *EagerNode, keys []any) (Stmt, error) {
	rel, c := n.Rel, n.Query
	if err := c.readable(); err != nil {
		return Stmt{}, err
	}
	pk := c.model.Columns[c.model.PK].Name
	keyCol := c.table + "." + rel.ChildKey
	if rel.Pivot != "" {
		keyCol = rel.Pivot + "." + rel.PivotOwner
	}
	var w writer
	inner := func(rank bool) {
		w.qual = c.table
		w.str("SELECT ")
		w.projection(c)
		if rel.Pivot != "" {
			w.str(", ")
			w.ident(keyCol)
			w.str(" AS \"origo_owner\"")
		}
		if rank {
			w.str(", ROW_NUMBER() OVER (PARTITION BY ")
			w.ident(keyCol)
			w.str(" ORDER BY ")
			w.childOrder(c, pk, false)
			w.str(") AS \"origo_rn\"")
		}
		w.str(" FROM ")
		w.ident(c.table)
		if rel.Pivot != "" {
			w.str(" JOIN ")
			w.ident(rel.Pivot)
			w.str(" ON ")
			w.ident(rel.Pivot + "." + rel.PivotRelated)
			w.str(" = ")
			w.ident(c.table + "." + rel.ChildKey)
		}
		w.str(" WHERE ")
		w.ident(keyCol)
		w.str(" IN (")
		for i, k := range keys {
			if i > 0 {
				w.str(", ")
			}
			w.arg(k)
		}
		w.str(")")
		if conds := c.conditions(); len(conds) > 0 {
			w.str(" AND ")
			w.group(conds, OpAnd, true)
		}
	}
	if !c.hasLimit {
		inner(false)
		w.str(" ORDER BY ")
		w.childOrder(c, pk, false)
		return w.stmt(false)
	}
	w.str("SELECT ")
	w.columns(c.model.Names())
	for _, r := range c.counts {
		w.str(", ")
		w.ident(CountAlias(r))
	}
	if rel.Pivot != "" {
		w.str(", \"origo_owner\"")
	}
	w.str(" FROM (")
	inner(true)
	w.qual = ""
	w.str(") AS \"origo_ranked\" WHERE \"origo_rn\" <= ")
	w.arg(c.limit)
	w.str(" ORDER BY ")
	// Outside the ranked derived table only its output names exist.
	w.childOrder(c, pk, true)
	return w.stmt(false)
}

// childOrder writes the child's orders plus its key as the tiebreaker.
func (w *writer) childOrder(c Query, pk string, bare bool) {
	for _, o := range c.orders {
		if o.expr != nil {
			w.err = Fail(ErrUnsupported, "with", "", "an eager load cannot order by a raw expression")
			return
		}
		col := o.col
		if _, name, ok := strings.Cut(col, "."); ok && bare {
			col = name
		}
		w.col(col)
		if o.desc {
			w.str(" DESC")
		}
		w.str(", ")
	}
	w.col(pk)
}

// keyOf returns the comparable key in field fv, dereferencing a pointer, or
// false for a nil pointer or zero-length key.
func keyOf(fv reflect.Value) (any, bool, error) {
	if fv.Kind() == reflect.Pointer {
		if fv.IsNil() {
			return nil, false, nil
		}
		fv = fv.Elem()
	}
	if !fv.Type().Comparable() {
		return nil, false, Fail(ErrUnsupported, "with", "", "relationship keys must be comparable")
	}
	return fv.Interface(), true, nil
}

// LoadEager loads the relationships of nodes into parents, addressable
// struct values of model d, one query per edge and key batch.
func LoadEager(ctx context.Context, d *Desc, parents []reflect.Value, nodes []*EagerNode) error {
	for _, n := range nodes {
		kids, err := loadEdge(ctx, d, parents, n)
		if err != nil {
			return err
		}
		if len(n.Kids) > 0 && len(kids) > 0 {
			if err := LoadEager(ctx, n.Rel.Target, kids, n.Kids); err != nil {
				return err
			}
		}
	}
	return nil
}

// LoadMissing loads each node into the parents whose relationship field is
// still nil, and descends into the records of the fields already loaded.
func LoadMissing(ctx context.Context, d *Desc, parents []reflect.Value, nodes []*EagerNode) error {
	for _, n := range nodes {
		var missing, kids []reflect.Value
		for _, p := range parents {
			fv := p.FieldByIndex(n.Rel.Edge.Path)
			switch {
			case fv.IsNil():
				missing = append(missing, p)
			case fv.Kind() == reflect.Slice:
				for i := range fv.Len() {
					kids = append(kids, fv.Index(i))
				}
			default:
				kids = append(kids, fv.Elem())
			}
		}
		if len(missing) > 0 {
			if err := LoadEager(ctx, d, missing, []*EagerNode{n}); err != nil {
				return err
			}
		}
		if len(n.Kids) > 0 && len(kids) > 0 {
			if err := LoadMissing(ctx, n.Rel.Target, kids, n.Kids); err != nil {
				return err
			}
		}
	}
	return nil
}

func loadEdge(ctx context.Context, d *Desc, parents []reflect.Value, n *EagerNode) ([]reflect.Value, error) {
	rel, e, target := n.Rel, n.Rel.Edge, n.Rel.Target
	pi, _ := d.Lookup(rel.ParentKey)
	parentKeyPath := d.Columns[pi].Path
	// Distinct keys in first-seen order and the parents holding each.
	var keys []any
	holders := map[any][]int{}
	for i, p := range parents {
		k, ok, err := keyOf(p.FieldByIndex(parentKeyPath))
		if err != nil {
			return nil, err
		}
		if !ok {
			continue
		}
		if _, seen := holders[k]; !seen {
			keys = append(keys, k)
		}
		holders[k] = append(holders[k], i)
	}
	many := e.Kind == dbmeta.HasMany || e.Kind == dbmeta.BelongsToMany
	sliceT := reflect.SliceOf(target.Type)
	if many {
		for _, p := range parents {
			p.FieldByIndex(e.Path).Set(reflect.MakeSlice(sliceT, 0, 0))
		}
	} else {
		for _, p := range parents {
			p.FieldByIndex(e.Path).SetZero()
		}
	}
	if len(keys) == 0 {
		return nil, nil
	}
	// Rows of every batch, with the parent key each belongs to.
	rows := reflect.MakeSlice(sliceT, 0, 0)
	var owners []any
	var ownerT reflect.Type
	if rel.Pivot != "" {
		ownerT = d.Type.FieldByIndex(d.Columns[d.PK].Path).Type
	}
	batch, err := batchSize(n, keys[0], DialectOf(ctx).MaxParams())
	if err != nil {
		return nil, err
	}
	for chunk := range slices.Chunk(keys, batch) {
		st, err := eagerStmt(n, chunk)
		if err != nil {
			return nil, err
		}
		err = RunQuery(ctx, st, func(r *sql.Rows) error {
			got, own, err := scanOwned(ctx, r, target, ownerT)
			if err != nil {
				return err
			}
			rows = reflect.AppendSlice(rows, got)
			owners = append(owners, own...)
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	// Group row indexes by the parent key they belong to.
	groups := map[any][]int{}
	ci, _ := target.Lookup(rel.ChildKey)
	childKeyPath := target.Columns[ci].Path
	for i := range rows.Len() {
		var k any
		if rel.Pivot != "" {
			k = owners[i]
		} else {
			var ok bool
			if k, ok, err = keyOf(rows.Index(i).FieldByIndex(childKeyPath)); err != nil {
				return nil, err
			} else if !ok {
				continue
			}
		}
		groups[k] = append(groups[k], i)
	}
	var kids []reflect.Value
	switch e.Kind {
	case dbmeta.BelongsTo:
		for _, k := range keys {
			idx := groups[k]
			if len(idx) == 0 {
				continue
			}
			// The owner key is the target's key: one record, shared by
			// every parent pointing to it.
			ptr := reflect.New(target.Type)
			ptr.Elem().Set(rows.Index(idx[0]))
			kids = append(kids, ptr.Elem())
			for _, pi := range holders[k] {
				parents[pi].FieldByIndex(e.Path).Set(ptr)
			}
		}
	case dbmeta.HasOne:
		for _, k := range keys {
			idx := groups[k]
			if len(idx) == 0 {
				continue
			}
			if len(idx) > 1 {
				return nil, &Error{Kind: ErrMultipleRows, Model: d.Name, Clause: "with", Name: e.Name, Detail: "has_one found more than one related record"}
			}
			for _, pi := range holders[k] {
				ptr := reflect.New(target.Type)
				ptr.Elem().Set(rows.Index(idx[0]))
				parents[pi].FieldByIndex(e.Path).Set(ptr)
				kids = append(kids, ptr.Elem())
			}
		}
	default:
		for _, k := range keys {
			idx := groups[k]
			if len(idx) == 0 {
				continue
			}
			for _, pi := range holders[k] {
				s := reflect.MakeSlice(sliceT, len(idx), len(idx))
				for j, ri := range idx {
					s.Index(j).Set(rows.Index(ri))
				}
				parents[pi].FieldByIndex(e.Path).Set(s)
				for j := range len(idx) {
					kids = append(kids, s.Index(j))
				}
			}
		}
	}
	return kids, nil
}

// batchSize returns how many keys fit in one eager query.
func batchSize(n *EagerNode, sample any, limit int) (int, error) {
	st, err := eagerStmt(n, []any{sample})
	if err != nil {
		return 0, err
	}
	b := min(MaxBatch, limit) - (len(st.Args) - 1)
	if b < 1 {
		return 0, Fail(ErrInvalidQuery, "with", n.Rel.Edge.Name, "the relationship query has too many parameters")
	}
	return b, nil
}

// scanOwned scans model rows of d, plus an origo_owner column into values
// of ownerT when ownerT is not nil.
func scanOwned(ctx context.Context, rows *sql.Rows, d *Desc, ownerT reflect.Type) (reflect.Value, []any, error) {
	cols, err := rows.Columns()
	if err != nil {
		return reflect.Value{}, nil, err
	}
	n := len(cols)
	if ownerT != nil {
		if n == 0 || cols[n-1] != "origo_owner" {
			return reflect.Value{}, nil, Fail(ErrInvalidQuery, "scan", "", "missing owner column")
		}
		n--
	}
	ts, err := d.plan(cols[:n], true)
	if err != nil {
		return reflect.Value{}, nil, err
	}
	out := reflect.MakeSlice(reflect.SliceOf(d.Type), 0, 0)
	dests := make([]any, len(cols))
	var owners []any
	tmp := reflect.New(d.Type).Elem()
	for rows.Next() {
		tmp.SetZero()
		bind(ctx, tmp, ts, cols, dests)
		var owner reflect.Value
		if ownerT != nil {
			owner = reflect.New(ownerT)
			dests[n] = owner.Interface()
		}
		if err := rows.Scan(dests...); err != nil {
			return reflect.Value{}, nil, errScan(err)
		}
		out = reflect.Append(out, tmp)
		if ownerT != nil {
			owners = append(owners, owner.Elem().Interface())
		}
	}
	clear(dests)
	return out, owners, nil
}

// ParentKeyOf returns the key of the relationship rel in parent, or false when
// it is null.
func (r Rel) ParentKeyOf(d *Desc, parent reflect.Value) (any, bool, error) {
	i, _ := d.Lookup(r.ParentKey)
	return keyOf(parent.FieldByIndex(d.Columns[i].Path))
}
