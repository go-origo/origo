// Package model maps plain Go structs to tables and queries them with the
// same predicates as package db:
//
//	type Post struct {
//		ID        int64
//		UserID    int64
//		Title     string
//		Votes     int64
//		CreatedAt time.Time
//		UpdatedAt time.Time
//		DeletedAt model.DeletedAt
//		User      *User     `model:"belongs_to"`
//		Comments  []Comment `model:"has_many"`
//		CommentsCount int64 `model:"count=comments"`
//	}
//
//	posts, err := model.Query[Post]().
//		Where(db.Eq("published", true), db.GT("votes", 100)).
//		With("user", "comments.user").
//		OrderByDesc("id").Limit(10).Get(ctx)
//
// A model is a named struct with an ID field or one db:",pk" field. Its table
// is the plural snake_case of the type name (Post → posts, Category →
// categories) unless a value-receiver TableName method says otherwise. Every
// exported field is a column named by the snake_case of its name (UserID →
// user_id) or by its db tag:
//
//	db:"-"            not mapped
//	db:"name"         column name
//	db:",pk"          the primary key, instead of ID
//	db:",default"     omitted from Create while zero, so the database default applies
//	db:",json"        one JSON column, encoded like every origo channel
//	db:",embed"       the fields of a struct value, flattened
//
// A field of type hash.Encrypted (origo/hash) is a text column that holds
// ciphertext: the writes of this package encrypt it, from the plain value too, as
// in db.Values{"github_token": token}, and the reads decrypt it. A nullable
// column takes a *hash.Encrypted.
//
// CreatedAt and UpdatedAt (time.Time or *time.Time) are maintained by the
// writes. A DeletedAt field of type model.DeletedAt turns deletes into soft
// deletes: queries skip deleted records unless WithTrashed or OnlyTrashed.
//
// Relationships are tagged fields: model:"belongs_to" (*User, with user_id
// on this model), "has_one" (*Profile, with user_id on Profile), "has_many"
// ([]Comment, with post_id on Comment) and "belongs_to_many" ([]Role, through
// the pivot table role_user). Options override the conventions:
// foreign_key, owner_key, local_key, and table, foreign_pivot_key and
// related_pivot_key. Relationships load only when asked with With, Load or
// LoadMany, one query per relationship and key batch; writes never touch
// them, except the relationship functions (Associate, CreateRelated, Attach,
// Detach, Sync). A field model:"count=comments" receives WithCount.
//
// Optional pointer-receiver hooks func(context.Context) error named
// BeforeCreate, AfterCreate, BeforeUpdate, AfterUpdate, BeforeDelete and
// AfterDelete run inside a transaction (a savepoint when one is active)
// around the single-record writes, before it commits. Bulk builder writes
// and InsertMany run no hooks.
//
// Column and relationship names are checked against the model before any
// SQL runs; a mistake returns an error matching db.ErrUnknownColumn or
// db.ErrUnknownRelation with a suggestion. Descriptors are compiled once per
// type, on first use or when the app starts for the types listed in
// db.Config.Models, which fails startup without connecting.
package model

import (
	"context"
	"iter"
	"reflect"
	"strings"

	db "github.com/go-origo/origo/database"
	"github.com/go-origo/origo/database/internal/plan"
	"github.com/go-origo/origo/internal/dbmeta"
)

// DeletedAt is a nullable timestamp that makes a model soft-deletable.
type DeletedAt = plan.DeletedAt

// Of returns the registration of T for db.Config.Models.
func Of[T any]() db.Model { return plan.NewModel(reflect.TypeFor[T]()) }

// Builder is an immutable query on the table of model T. Every method
// returns a new Builder; building does no I/O.
type Builder[T any] struct {
	q    plan.Query
	with []plan.EagerReq
}

// Relation is a constrained relationship query for WithQuery: a Builder of
// the related model.
type Relation interface {
	relation() (plan.Query, []plan.EagerReq)
}

func (b Builder[T]) relation() (plan.Query, []plan.EagerReq) { return b.q, b.with }

// Query starts a query on T. An invalid T is reported by every terminal.
func Query[T any]() Builder[T] {
	d, err := describe[T]()
	return Builder[T]{q: plan.ForModel(d, err)}
}

func (b Builder[T]) set(q plan.Query) Builder[T] { return Builder[T]{q: q, with: b.with} }

// Where adds conditions; arguments and repeated calls are joined with AND.
// Column names must be columns of T.
func (b Builder[T]) Where(parts ...db.Predicate) Builder[T] { return b.set(b.q.Where(parts...)) }

// OrderBy appends an ascending order.
func (b Builder[T]) OrderBy(column string) Builder[T] { return b.set(b.q.Order(column, false)) }

// OrderByDesc appends a descending order.
func (b Builder[T]) OrderByDesc(column string) Builder[T] { return b.set(b.q.Order(column, true)) }

// Latest appends a descending order on column.
func (b Builder[T]) Latest(column string) Builder[T] { return b.OrderByDesc(column) }

// Oldest appends an ascending order on column.
func (b Builder[T]) Oldest(column string) Builder[T] { return b.OrderBy(column) }

// OrderByRaw appends an ascending order on (e), such as
// db.Raw("CASE WHEN status = ? THEN 0 ELSE 1 END", "open"). Cursor
// pagination and WithQuery loads reject it.
func (b Builder[T]) OrderByRaw(e db.Expr) Builder[T] { return b.set(b.q.OrderRaw(e, false)) }

// OrderByRawDesc appends a descending order on (e).
func (b Builder[T]) OrderByRawDesc(e db.Expr) Builder[T] { return b.set(b.q.OrderRaw(e, true)) }

// WhereRaw adds the raw boolean fragment e, like Where(db.Cond(e)). Its
// columns are not checked against T.
func (b Builder[T]) WhereRaw(e db.Expr) Builder[T] { return b.Where(db.Cond(e)) }

// ToSQL compiles the main SELECT of Get without running it: PostgreSQL $n
// placeholders and their arguments, kept apart. Eager loads run their own
// statements and are not included. The text is the PostgreSQL form even on
// SQLite, as db.Builder.ToSQL describes.
func (b Builder[T]) ToSQL() (string, []any, error) {
	if _, err := b.tree(); err != nil {
		return "", nil, err
	}
	st, err := b.q.SelectStmt(plan.All)
	if err != nil {
		return "", nil, err
	}
	return st.SQL, st.Args, nil
}

// Limit replaces the row limit. Limit(0) returns no rows. In WithQuery it
// limits the records of each parent.
func (b Builder[T]) Limit(n int) Builder[T] { return b.set(b.q.Limit(n)) }

// Offset replaces the number of rows skipped.
func (b Builder[T]) Offset(n int) Builder[T] { return b.set(b.q.Offset(n)) }

// ForUpdate locks the selected rows; it needs a db.Transaction.
func (b Builder[T]) ForUpdate() Builder[T] { return b.set(b.q.Lock(plan.LockUpdate)) }

// ForShare share-locks the selected rows; it needs a db.Transaction.
func (b Builder[T]) ForShare() Builder[T] { return b.set(b.q.Lock(plan.LockShare)) }

// SkipLocked skips rows other transactions locked; it needs ForUpdate or ForShare.
func (b Builder[T]) SkipLocked() Builder[T] { return b.set(b.q.SkipLocked()) }

// AllowGlobal lets the bulk writes of the returned Builder run without a
// Where. It does not waive invalid predicates.
func (b Builder[T]) AllowGlobal() Builder[T] { return b.set(b.q.AllowGlobal()) }

// WithTrashed includes soft-deleted records.
func (b Builder[T]) WithTrashed() Builder[T] { return b.set(b.q.Trashed(plan.WithTrashed)) }

// OnlyTrashed selects only soft-deleted records.
func (b Builder[T]) OnlyTrashed() Builder[T] { return b.set(b.q.Trashed(plan.OnlyTrashed)) }

// Scope applies reusable query functions in order. Prefer plain predicates
// for pure filters; a scope can also order or load.
func (b Builder[T]) Scope(scopes ...func(Builder[T]) Builder[T]) Builder[T] {
	for _, s := range scopes {
		if s == nil {
			return b.set(b.q.Fail(&db.Error{Kind: db.ErrInvalidQuery, Clause: "scope", Detail: "nil scope"}))
		}
		b = s(b)
	}
	return b
}

// With eager-loads relationships by dot path, such as "comments.user", with
// one query per relationship and key batch after the records are read.
// Paths are checked before any SQL runs. Children with the same belongs_to
// key share one loaded *T: changing it through one changes it for all.
func (b Builder[T]) With(paths ...string) Builder[T] {
	reqs := make([]plan.EagerReq, len(paths))
	for i, p := range paths {
		reqs[i] = plan.EagerReq{Path: p}
	}
	return Builder[T]{q: b.q, with: append(b.with[:len(b.with):len(b.with)], reqs...)}
}

// WithQuery eager-loads one relationship constrained by q, a Builder of the
// related model: its conditions and order apply, and its Limit applies to
// each parent. Its own With paths load below this one.
func (b Builder[T]) WithQuery(path string, q Relation) Builder[T] {
	if q == nil {
		return b.set(b.q.Fail(&db.Error{Kind: db.ErrInvalidQuery, Clause: "with", Name: path, Detail: "nil query"}))
	}
	sub, subWith := q.relation()
	reqs := []plan.EagerReq{{Path: path, Query: &sub}}
	for _, w := range subWith {
		reqs = append(reqs, plan.EagerReq{Path: path + "." + w.Path, Query: w.Query})
	}
	return Builder[T]{q: b.q, with: append(b.with[:len(b.with):len(b.with)], reqs...)}
}

// Has keeps records with at least one related record on the dot path.
func (b Builder[T]) Has(path string) Builder[T] { return b.whereHas(false, path, nil) }

// DoesntHave keeps records without related records on the dot path.
func (b Builder[T]) DoesntHave(path string) Builder[T] { return b.whereHas(true, path, nil) }

// WhereHas keeps records with a related record on the dot path matching
// conditions, checked against the related model.
func (b Builder[T]) WhereHas(path string, conditions ...db.Predicate) Builder[T] {
	if len(conditions) == 0 {
		return b.set(b.q.Fail(&db.Error{Kind: db.ErrInvalidPredicate, Clause: "where has", Name: path, Detail: "WhereHas without predicates; use Has"}))
	}
	return b.whereHas(false, path, conditions)
}

func (b Builder[T]) whereHas(not bool, path string, conds []db.Predicate) Builder[T] {
	if b.q.Err() != nil {
		return b
	}
	p, err := relExists(b.q.Model(), strings.Split(path, "."), conds)
	if err != nil {
		return b.set(b.q.Fail(err))
	}
	if not {
		p = plan.Group(plan.OpNot, []plan.Predicate{p})
	}
	return b.Where(p)
}

// relExists builds nested EXISTS predicates along segs, the conditions on
// the last relationship.
func relExists(d *plan.Desc, segs []string, conds []db.Predicate) (plan.Predicate, error) {
	if len(segs) > plan.MaxEagerDepth {
		return plan.Predicate{}, &db.Error{Kind: db.ErrInvalidQuery, Model: d.Name, Clause: "where has", Detail: "relationship path too deep"}
	}
	rel, err := d.Relation(segs[0])
	if err != nil {
		return plan.Predicate{}, err
	}
	child := rel.Child
	if len(segs) > 1 {
		inner, err := relExists(rel.Target, segs[1:], conds)
		if err != nil {
			return plan.Predicate{}, err
		}
		child = child.Where(inner)
	} else if len(conds) > 0 {
		child = child.Where(conds...)
	}
	if err := child.Err(); err != nil {
		return plan.Predicate{}, err
	}
	rel.Child = child
	return plan.RelExists(false, rel), nil
}

// WithCount fills each record's model:"count=relation" field with the
// number of related records, in the same query.
func (b Builder[T]) WithCount(relations ...string) Builder[T] {
	q := b.q
	for _, r := range relations {
		q = q.WithCount(r)
	}
	return b.set(q)
}

// tree validates the eager loads before any SQL.
func (b Builder[T]) tree() ([]*plan.EagerNode, error) {
	if err := b.q.Err(); err != nil {
		return nil, err
	}
	if len(b.with) == 0 {
		return nil, nil
	}
	return plan.EagerTree(b.q.Model(), b.with)
}

// load runs the eager loads of tree on the records of rows, a []T.
func load(ctx context.Context, d *plan.Desc, rows reflect.Value, tree []*plan.EagerNode) error {
	if len(tree) == 0 || rows.Len() == 0 {
		return nil
	}
	parents := make([]reflect.Value, rows.Len())
	for i := range parents {
		parents[i] = rows.Index(i)
	}
	return plan.LoadEager(ctx, d, parents, tree)
}

func (b Builder[T]) read(ctx context.Context, mode plan.SelectMode, max int) (reflect.Value, error) {
	tree, err := b.tree()
	if err != nil {
		return reflect.Value{}, err
	}
	st, err := b.q.SelectStmt(mode)
	if err != nil {
		return reflect.Value{}, err
	}
	rows, err := plan.Select(ctx, st, b.q.Model(), true, max)
	if err != nil {
		return reflect.Value{}, err
	}
	if mode != plan.All {
		if err := plan.One(rows); err != nil {
			return reflect.Value{}, err
		}
	}
	if err := load(ctx, b.q.Model(), rows, tree); err != nil {
		return reflect.Value{}, err
	}
	return rows, nil
}

// Get returns every matching record; an empty result is a non-nil empty slice.
func (b Builder[T]) Get(ctx context.Context) ([]T, error) {
	rows, err := b.read(ctx, plan.All, 0)
	if err != nil {
		return nil, err
	}
	return rows.Interface().([]T), nil
}

// First returns the first matching record, or an error matching
// db.ErrNotFound. Order the query for a deterministic choice.
func (b Builder[T]) First(ctx context.Context) (T, error) { return b.one(ctx, plan.First) }

// Sole returns the only matching record. It fails with db.ErrNotFound
// without rows and db.ErrMultipleRows with more than one.
func (b Builder[T]) Sole(ctx context.Context) (T, error) { return b.one(ctx, plan.Sole) }

func (b Builder[T]) one(ctx context.Context, mode plan.SelectMode) (T, error) {
	var zero T
	rows, err := b.read(ctx, mode, 2)
	if err != nil {
		return zero, err
	}
	return rows.Index(0).Interface().(T), nil
}

// Count returns the number of matching records, ignoring order, limit,
// offset and eager loads; an invalid eager path still fails.
func (b Builder[T]) Count(ctx context.Context) (int64, error) {
	if _, err := b.tree(); err != nil {
		return 0, err
	}
	return plan.Count(ctx, b.q)
}

// Exists reports whether a record matches, honoring limit and offset and
// skipping eager loads.
func (b Builder[T]) Exists(ctx context.Context) (bool, error) {
	if _, err := b.tree(); err != nil {
		return false, err
	}
	return plan.Exists(ctx, b.q)
}

// bulk rejects eager loads on a write, which would otherwise be ignored.
func (b Builder[T]) bulk(op string) error {
	if err := b.q.Err(); err != nil {
		return err
	}
	if len(b.with) > 0 {
		return &db.Error{Kind: db.ErrInvalidQuery, Model: b.q.Model().Name, Clause: op, Detail: "eager loads do not apply to writes"}
	}
	return nil
}

// Update sets values on the matching records and returns how many changed,
// in one statement without hooks. Keys must be writable columns of T;
// UpdatedAt is set unless values sets it. It needs a Where, or AllowGlobal:
// the soft-delete filter does not count.
func (b Builder[T]) Update(ctx context.Context, values db.Values) (int64, error) {
	if err := b.bulk("update"); err != nil {
		return 0, err
	}
	d := b.q.Model()
	vals, err := writeValues(d, values)
	if err != nil {
		return 0, err
	}
	if len(vals) > 0 {
		touch(ctx, d, vals)
	}
	st, err := b.q.UpdateStmt(vals, false)
	if err != nil {
		return 0, err
	}
	return plan.Affected(ctx, st)
}

// Increment adds amount to column on the matching records in one atomic
// UPDATE, also refreshing UpdatedAt.
func (b Builder[T]) Increment(ctx context.Context, column string, amount int64) (int64, error) {
	if err := b.bulk("update"); err != nil {
		return 0, err
	}
	d := b.q.Model()
	if err := writable(d, column); err != nil {
		return 0, err
	}
	extra := map[string]any{}
	touch(ctx, d, extra)
	st, err := b.q.IncrementStmt(column, amount, extra, false)
	if err != nil {
		return 0, err
	}
	return plan.Affected(ctx, st)
}

// Decrement subtracts amount from column; see Increment.
func (b Builder[T]) Decrement(ctx context.Context, column string, amount int64) (int64, error) {
	if amount == -amount && amount != 0 {
		return 0, &db.Error{Kind: db.ErrInvalidQuery, Clause: "update", Name: column, Detail: "amount out of range"}
	}
	return b.Increment(ctx, column, -amount)
}

// Delete deletes the matching records, softly for a model with DeletedAt,
// in one statement without hooks. It needs a Where, or AllowGlobal.
func (b Builder[T]) Delete(ctx context.Context) (int64, error) {
	if err := b.bulk("delete"); err != nil {
		return 0, err
	}
	d := b.q.Model()
	if d.SoftDelete < 0 {
		st, err := b.q.DeleteStmt()
		if err != nil {
			return 0, err
		}
		return plan.Affected(ctx, st)
	}
	st, err := b.q.UpdateStmt(map[string]any{d.Columns[d.SoftDelete].Name: now(ctx)}, false)
	if err != nil {
		return 0, err
	}
	return plan.Affected(ctx, st)
}

// ForceDelete physically deletes the matching records, soft-deleted or not
// unless OnlyTrashed. It needs a Where, or AllowGlobal.
func (b Builder[T]) ForceDelete(ctx context.Context) (int64, error) {
	if err := b.bulk("delete"); err != nil {
		return 0, err
	}
	q := b.q
	if d := q.Model(); d.SoftDelete >= 0 && q.TrashMode() != plan.OnlyTrashed {
		q = q.Trashed(plan.WithTrashed)
	}
	st, err := q.DeleteStmt()
	if err != nil {
		return 0, err
	}
	return plan.Affected(ctx, st)
}

// Restore clears DeletedAt on the matching soft-deleted records. It needs a
// Where, or AllowGlobal.
func (b Builder[T]) Restore(ctx context.Context) (int64, error) {
	if err := b.bulk("restore"); err != nil {
		return 0, err
	}
	d := b.q.Model()
	q := b.q.Trashed(plan.OnlyTrashed)
	if err := q.Err(); err != nil {
		return 0, err
	}
	st, err := q.UpdateStmt(map[string]any{d.Columns[d.SoftDelete].Name: nil}, false)
	if err != nil {
		return 0, err
	}
	return plan.Affected(ctx, st)
}

// paged orders a model query by its key after any explicit order, so
// pages and chunks are stable.
func (b Builder[T]) paged(op string) (plan.Query, error) {
	if err := b.q.Err(); err != nil {
		return plan.Query{}, err
	}
	_, lim := b.q.HasLimit()
	if lim || b.q.HasOffset() || b.q.Locked() {
		return plan.Query{}, &db.Error{Kind: db.ErrInvalidQuery, Model: b.q.Model().Name, Clause: op, Detail: "remove Limit, Offset and locks; the page sets them"}
	}
	d := b.q.Model()
	pk := d.Columns[d.PK].Name
	cols, _ := b.q.Orders()
	if len(cols) == 0 || cols[len(cols)-1] != pk {
		return b.q.Order(pk, false), nil
	}
	return b.q, nil
}

// Paginate returns page p of the records plus the total count; it orders
// by the key after any explicit order. Eager loads run on the page only.
func (b Builder[T]) Paginate(ctx context.Context, p db.PageRequest) (db.Paginator[T], error) {
	q, err := b.paged("paginate")
	if err != nil {
		return db.Paginator[T]{}, err
	}
	if _, err := b.tree(); err != nil {
		return db.Paginator[T]{}, err
	}
	off, err := p.Window(ctx)
	if err != nil {
		return db.Paginator[T]{}, err
	}
	total, err := plan.Count(ctx, b.q)
	if err != nil {
		return db.Paginator[T]{}, err
	}
	rows, err := Builder[T]{q: q.Limit(p.Size()).Offset(off), with: b.with}.Get(ctx)
	if err != nil {
		return db.Paginator[T]{}, err
	}
	return db.Paginator[T]{Data: rows, CurrentPage: p.Number(), PerPage: p.Size(), Total: total, LastPage: db.LastPage(total, p.Size())}, nil
}

// SimplePaginate returns page p of the records and whether more follow,
// reading one extra row instead of counting.
func (b Builder[T]) SimplePaginate(ctx context.Context, p db.PageRequest) (db.SimplePaginator[T], error) {
	q, err := b.paged("paginate")
	if err != nil {
		return db.SimplePaginator[T]{}, err
	}
	if _, err := b.tree(); err != nil {
		return db.SimplePaginator[T]{}, err
	}
	off, err := p.Window(ctx)
	if err != nil {
		return db.SimplePaginator[T]{}, err
	}
	rows, err := Builder[T]{q: q.Limit(p.Size() + 1).Offset(off)}.read(ctx, plan.All, 0)
	if err != nil {
		return db.SimplePaginator[T]{}, err
	}
	more := rows.Len() > p.Size()
	if more {
		rows = rows.Slice(0, p.Size())
	}
	// The extra row is trimmed before loading relationships.
	tree, _ := b.tree()
	if err := load(ctx, b.q.Model(), rows, tree); err != nil {
		return db.SimplePaginator[T]{}, err
	}
	return db.SimplePaginator[T]{Data: rows.Interface().([]T), CurrentPage: p.Number(), PerPage: p.Size(), HasMore: more}, nil
}

// CursorPaginate returns the records after c's token, seeking on the order
// columns plus the key instead of an offset. Order columns must not be
// nullable.
func (b Builder[T]) CursorPaginate(ctx context.Context, c db.CursorRequest) (db.CursorPaginator[T], error) {
	q, err := b.paged("cursor")
	if err != nil {
		return db.CursorPaginator[T]{}, err
	}
	if q.RawOrdered() {
		return db.CursorPaginator[T]{}, &db.Error{Kind: db.ErrUnsupported, Model: q.Model().Name, Clause: "cursor", Detail: "cursor pagination cannot seek on a raw order"}
	}
	tree, err := b.tree()
	if err != nil {
		return db.CursorPaginator[T]{}, err
	}
	if err := c.Check(ctx); err != nil {
		return db.CursorPaginator[T]{}, err
	}
	d := q.Model()
	cols, desc := q.Orders()
	paths, types, err := plan.OrderFields(d, cols)
	if err != nil {
		return db.CursorPaginator[T]{}, err
	}
	page := q
	if c.Token() != "" {
		vals, err := plan.DecodeCursor(c.Token(), cols, desc, types)
		if err != nil {
			return db.CursorPaginator[T]{}, err
		}
		page = page.Where(plan.Seek(cols, desc, vals))
	}
	rows, err := Builder[T]{q: page.Limit(c.Size() + 1)}.read(ctx, plan.All, 0)
	if err != nil {
		return db.CursorPaginator[T]{}, err
	}
	out := db.CursorPaginator[T]{PerPage: c.Size()}
	if rows.Len() > c.Size() {
		rows, out.HasMore = rows.Slice(0, c.Size()), true
		last := rows.Index(rows.Len() - 1)
		vals := make([]reflect.Value, len(paths))
		for i, p := range paths {
			vals[i] = last.FieldByIndex(p)
		}
		if out.NextCursor, err = plan.EncodeCursor(cols, desc, vals); err != nil {
			return db.CursorPaginator[T]{}, err
		}
	}
	if err := load(ctx, d, rows, tree); err != nil {
		return db.CursorPaginator[T]{}, err
	}
	out.Data = rows.Interface().([]T)
	return out, nil
}

// Cursor yields the records one at a time from a single query, which holds
// one connection (or the transaction) until the loop ends. It rejects eager
// loads; use Chunk or LazyByID to load relationships per batch.
func (b Builder[T]) Cursor(ctx context.Context) iter.Seq2[T, error] {
	return func(yield func(T, error) bool) {
		if len(b.with) > 0 {
			var zero T
			yield(zero, &db.Error{Kind: db.ErrInvalidQuery, Clause: "cursor", Detail: "Cursor cannot eager-load; use Chunk or LazyByID"})
			return
		}
		for v, err := range plan.Rows(ctx, b.q, b.q.Model(), true) {
			var t T
			if err == nil {
				t = v.Interface().(T)
			}
			if !yield(t, err) {
				return
			}
		}
	}
}

// Chunk yields the records in slices of up to n, ordered by the key after
// any explicit order, one LIMIT/OFFSET query per slice plus its eager loads.
// Records written between batches can be skipped or repeated.
func (b Builder[T]) Chunk(ctx context.Context, n int) iter.Seq2[[]T, error] {
	return func(yield func([]T, error) bool) {
		q, err := b.paged("chunk")
		var tree []*plan.EagerNode
		if err == nil {
			tree, err = b.tree()
		}
		if err != nil {
			yield(nil, err)
			return
		}
		loader := func(rows reflect.Value) error { return load(ctx, q.Model(), rows, tree) }
		for v, err := range plan.Chunks(ctx, q, q.Model(), true, n, loader) {
			if err != nil {
				yield(nil, err)
				return
			}
			if !yield(v.Interface().([]T), nil) {
				return
			}
		}
	}
}

// LazyByID yields the records one at a time, reading n per query by
// increasing key, so writes between batches never repeat a record. The
// query must not set an order; eager loads run per batch.
func (b Builder[T]) LazyByID(ctx context.Context, n int) iter.Seq2[T, error] {
	return func(yield func(T, error) bool) {
		tree, err := b.tree()
		if err != nil {
			var zero T
			yield(zero, err)
			return
		}
		d := b.q.Model()
		loader := func(rows reflect.Value) error { return load(ctx, d, rows, tree) }
		for v, err := range plan.ByKey(ctx, b.q, d, true, d.Columns[d.PK].Name, n, loader) {
			var t T
			if err == nil {
				t = v.Interface().(T)
			}
			if !yield(t, err) {
				return
			}
		}
	}
}

func describe[T any]() (*plan.Desc, error) { return plan.DescribeModel(reflect.TypeFor[T]()) }

// writable checks that column is a column a write may set.
func writable(d *plan.Desc, column string) error {
	i, ok := d.Lookup(column)
	if !ok {
		return nil // the query reports it with a suggestion
	}
	col := d.Columns[i]
	if col.PK || col.Role == dbmeta.RoleCreatedAt || col.Role == dbmeta.RoleDeletedAt {
		return &db.Error{Kind: db.ErrInvalidQuery, Model: d.Name, Clause: "update", Name: column, Detail: "the column is not writable"}
	}
	return nil
}

// writeValues checks and encodes values for a write.
func writeValues(d *plan.Desc, values db.Values) (map[string]any, error) {
	out := make(map[string]any, len(values)+1)
	for name, v := range values {
		if err := writable(d, name); err != nil {
			return nil, err
		}
		if i, ok := d.Lookup(name); ok {
			switch col := d.Columns[i]; {
			case col.JSON:
				var err error
				if v, err = plan.JSONValue(v); err != nil {
					return nil, err
				}
			case col.Encrypted:
				// Any other value would reach the database as plain text.
				fv := reflect.New(d.Type).Elem().FieldByIndex(col.Path)
				if err := assign(d, col, fv, v); err != nil {
					return nil, err
				}
				v = fv.Interface()
			}
		}
		out[name] = v
	}
	return out, nil
}

// touch sets UpdatedAt in vals unless it is already set.
func touch(ctx context.Context, d *plan.Desc, vals map[string]any) {
	for _, col := range d.Columns {
		if _, set := vals[col.Name]; col.Role == dbmeta.RoleUpdatedAt && !set {
			vals[col.Name] = now(ctx)
		}
	}
}
