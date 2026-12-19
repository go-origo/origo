package db

import (
	"context"
	"math"
	"reflect"

	"github.com/go-origo/origo/database/internal/plan"
)

// Predicate is an immutable condition built by Eq, In, And and the other
// constructors. Construction errors, such as an invalid column name or an
// empty IN list, are kept and returned by every terminal of a query using it.
// Its zero value is invalid.
type Predicate = plan.Predicate

// Column names a column on the right side of a comparison; see Col.
type Column = plan.Column

// Values maps column names to values for writes. Keys are written in sorted
// order. Never pass an unfiltered request map: choose the keys in code.
type Values map[string]any

// Col selects a column comparison: Eq("updated_at", Col("created_at")).
func Col(name string) Column { return plan.Col(name) }

// Eq is column = value. value must not be nil; use IsNull.
func Eq(column string, value any) Predicate { return plan.Compare(plan.OpEq, column, value) }

// Ne is column <> value.
func Ne(column string, value any) Predicate { return plan.Compare(plan.OpNe, column, value) }

// GT is column > value.
func GT(column string, value any) Predicate { return plan.Compare(plan.OpGT, column, value) }

// GTE is column >= value.
func GTE(column string, value any) Predicate { return plan.Compare(plan.OpGTE, column, value) }

// LT is column < value.
func LT(column string, value any) Predicate { return plan.Compare(plan.OpLT, column, value) }

// LTE is column <= value.
func LTE(column string, value any) Predicate { return plan.Compare(plan.OpLTE, column, value) }

// IsNull is column IS NULL.
func IsNull(column string) Predicate { return plan.Null(plan.OpIsNull, column) }

// NotNull is column IS NOT NULL.
func NotNull(column string) Predicate { return plan.Null(plan.OpNotNull, column) }

// In is column IN (values...). An empty list or a nil member is an error.
func In[T any](column string, values ...T) Predicate {
	return plan.List(plan.OpIn, column, anys(values))
}

// NotIn is column NOT IN (values...). An empty list or a nil member is an error.
func NotIn[T any](column string, values ...T) Predicate {
	return plan.List(plan.OpNotIn, column, anys(values))
}

func anys[T any](values []T) []any {
	out := make([]any, len(values))
	for i, v := range values {
		out[i] = v
	}
	return out
}

// Between is column BETWEEN low AND high, both inclusive.
func Between(column string, low, high any) Predicate {
	return plan.Range(plan.OpBetween, column, low, high)
}

// NotBetween is column NOT BETWEEN low AND high.
func NotBetween(column string, low, high any) Predicate {
	return plan.Range(plan.OpNotBetween, column, low, high)
}

// Like is column LIKE pattern ESCAPE '\': % and _ are wildcards and a
// backslash makes the next character literal.
func Like(column, pattern string) Predicate { return plan.Like(column, pattern) }

// Contains matches columns containing text literally.
func Contains(column, text string) Predicate {
	return plan.Like(column, "%"+plan.EscapeLike(text)+"%")
}

// StartsWith matches columns starting with text literally.
func StartsWith(column, text string) Predicate {
	return plan.Like(column, plan.EscapeLike(text)+"%")
}

// EndsWith matches columns ending with text literally.
func EndsWith(column, text string) Predicate {
	return plan.Like(column, "%"+plan.EscapeLike(text))
}

// And joins parts with AND. An empty group or an invalid part is an error.
func And(parts ...Predicate) Predicate { return plan.Group(plan.OpAnd, parts) }

// Or joins parts with OR, in parentheses. An empty group or an invalid part is an error.
func Or(parts ...Predicate) Predicate { return plan.Group(plan.OpOr, parts) }

// Not negates part.
func Not(part Predicate) Predicate { return plan.Group(plan.OpNot, []Predicate{part}) }

// Expr is an immutable raw SQL fragment built by Raw. Its zero value is invalid.
type Expr = plan.Expr

// Raw is a developer-written SQL fragment for what the builder does not
// model, such as CASE or a function call. Bind every value through a ?
// placeholder; ?? is a literal ?. The compiler numbers the placeholders with
// the rest of the statement. Never build sql from input: a fragment is
// trusted text. It is rejected, at the first terminal, when it contains ;,
// a comment, $, a backslash in a string literal, unbalanced parentheses or
// quotes, invalid UTF-8, or a ? touching a letter, digit or _ (where $n would
// merge with it), so it cannot reach outside its place in the statement.
// SQLite also quotes identifiers with backticks and [...], so a statement
// there fails before it runs, though ToSQL accepts it, when a fragment has a
// backtick, nested or unbalanced brackets, or a quoted ] or unbalanced
// parentheses inside brackets:
//
//	db.Raw("CASE WHEN votes > ? THEN 'hot' ELSE 'cold' END", 100)
//
// Column names in a fragment are written as is: they are not quoted, not
// checked against a model and not qualified inside subqueries.
func Raw(sql string, args ...any) Expr { return plan.Raw(sql, args) }

// Cond is the boolean fragment e as a Predicate, in parentheses, for Where,
// Having, And, Or and Not.
func Cond(e Expr) Predicate { return plan.RawPredicate(e) }

// Builder is an immutable query on one table. Every method returns a new
// Builder, so a base query can be shared and extended concurrently. Building
// does no I/O; terminals run on the app and transaction of their ctx.
type Builder struct{ q plan.Query }

// Table starts a query on table, optionally schema-qualified ("audit.events").
func Table(table string) Builder { return Builder{plan.Table(table)} }

// Where adds conditions; arguments and repeated calls are joined with AND.
func (b Builder) Where(parts ...Predicate) Builder { return Builder{b.q.Where(parts...)} }

// OrderBy appends an ascending order.
func (b Builder) OrderBy(column string) Builder { return Builder{b.q.Order(column, false)} }

// OrderByDesc appends a descending order.
func (b Builder) OrderByDesc(column string) Builder { return Builder{b.q.Order(column, true)} }

// Latest appends a descending order on column.
func (b Builder) Latest(column string) Builder { return b.OrderByDesc(column) }

// Oldest appends an ascending order on column.
func (b Builder) Oldest(column string) Builder { return b.OrderBy(column) }

// OrderByRaw appends an ascending order on (e). A union and cursor
// pagination reject it.
func (b Builder) OrderByRaw(e Expr) Builder { return Builder{b.q.OrderRaw(e, false)} }

// OrderByRawDesc appends a descending order on (e).
func (b Builder) OrderByRawDesc(e Expr) Builder { return Builder{b.q.OrderRaw(e, true)} }

// WhereRaw adds the raw boolean fragment e, like Where(Cond(e)).
func (b Builder) WhereRaw(e Expr) Builder { return b.Where(Cond(e)) }

// Limit replaces the row limit. Limit(0) returns no rows.
func (b Builder) Limit(n int) Builder { return Builder{b.q.Limit(n)} }

// Offset replaces the number of rows skipped.
func (b Builder) Offset(n int) Builder { return Builder{b.q.Offset(n)} }

// ForUpdate locks the selected rows; it needs a Transaction.
func (b Builder) ForUpdate() Builder { return Builder{b.q.Lock(plan.LockUpdate)} }

// ForShare share-locks the selected rows; it needs a Transaction.
func (b Builder) ForShare() Builder { return Builder{b.q.Lock(plan.LockShare)} }

// SkipLocked skips rows other transactions locked; it needs ForUpdate or ForShare.
func (b Builder) SkipLocked() Builder { return Builder{b.q.SkipLocked()} }

// Select appends projected columns. Without it every column is selected;
// spell out the projection of a join whose tables share column names.
func (b Builder) Select(columns ...string) Builder { return Builder{b.q.Select(columns...)} }

// SelectAs appends column AS alias. Aliases belong to this statement.
func (b Builder) SelectAs(column, alias string) Builder { return Builder{b.q.SelectAs(column, alias)} }

// SelectCount appends COUNT(column) AS alias, which counts non-null values.
// The alias is required.
func (b Builder) SelectCount(column, alias string) Builder {
	return Builder{b.q.SelectCount(column, alias)}
}

// SelectSum appends SUM(column) AS alias. The alias is required.
func (b Builder) SelectSum(column, alias string) Builder {
	return Builder{b.q.SelectSum(column, alias)}
}

// SelectRaw appends (e) AS alias. The alias names the output column, so it
// is required, and Having can refer to it like the alias of an aggregate.
func (b Builder) SelectRaw(e Expr, alias string) Builder { return Builder{b.q.SelectRaw(e, alias)} }

// Distinct removes duplicate rows.
func (b Builder) Distinct() Builder { return Builder{b.q.Distinct()} }

// Join adds an inner join of table on left = right, two qualified columns:
// Join("posts", "posts.user_id", "users.id"). With joins, every column must
// be qualified, except projection aliases in OrderBy and Having.
func (b Builder) Join(table, left, right string) Builder {
	return Builder{b.q.Join(plan.InnerJoin, table, left, right)}
}

// LeftJoin adds a left join of table on left = right.
func (b Builder) LeftJoin(table, left, right string) Builder {
	return Builder{b.q.Join(plan.LeftJoin, table, left, right)}
}

// RightJoin adds a right join of table on left = right.
func (b Builder) RightJoin(table, left, right string) Builder {
	return Builder{b.q.Join(plan.RightJoin, table, left, right)}
}

// CrossJoin adds a cross join of table.
func (b Builder) CrossJoin(table string) Builder {
	return Builder{b.q.Join(plan.CrossJoin, table, "", "")}
}

// GroupBy appends grouping columns.
func (b Builder) GroupBy(columns ...string) Builder { return Builder{b.q.GroupBy(columns...)} }

// Having adds group conditions, bound like Where. A name that is the alias
// of a SelectCount or SelectSum stands for the aggregate:
// Having(db.GT("posts", 1)).
func (b Builder) Having(parts ...Predicate) Builder { return Builder{b.q.Having(parts...)} }

// Union appends the rows of other, without duplicates. The branches must
// select the same columns; order, limit and offset of b apply to the union.
func (b Builder) Union(other Builder) Builder { return Builder{b.q.Union(other.q, false)} }

// UnionAll appends the rows of other, keeping duplicates.
func (b Builder) UnionAll(other Builder) Builder { return Builder{b.q.Union(other.q, true)} }

// InQuery is column IN (sub), where sub selects exactly one column.
func InQuery(column string, sub Builder) Predicate { return plan.Sub(plan.OpInQuery, column, sub.q) }

// NotInQuery is column NOT IN (sub).
func NotInQuery(column string, sub Builder) Predicate {
	return plan.Sub(plan.OpNotInQuery, column, sub.q)
}

// ExistsQuery is EXISTS (sub). sub may compare its columns with qualified
// columns of the enclosing query through Col.
func ExistsQuery(sub Builder) Predicate { return plan.Sub(plan.OpExists, "", sub.q) }

// NotExistsQuery is NOT EXISTS (sub).
func NotExistsQuery(sub Builder) Predicate { return plan.Sub(plan.OpNotExists, "", sub.q) }

// Pluck returns column of every matching row, in query order. q must have
// no projection of its own.
func Pluck[V any](ctx context.Context, q Builder, column string) ([]V, error) {
	if q.q.Projected() {
		return nil, plan.Fail(ErrInvalidQuery, "pluck", column, "the query already has a projection")
	}
	var out []V
	if err := q.Select(column).Get(ctx, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// Sum returns SUM(column) over the matching rows, or nil when the database
// returns NULL (no rows). q must be a plain filtered query.
func Sum[V any](ctx context.Context, q Builder, column string) (*V, error) {
	st, err := q.q.AggregateStmt(column)
	if err != nil {
		return nil, err
	}
	var out []*V
	d, err := plan.Describe(reflect.TypeFor[*V]())
	if err != nil {
		return nil, err
	}
	rows, err := plan.Select(ctx, st, d, false, 1)
	if err != nil {
		return nil, err
	}
	out = rows.Interface().([]*V)
	if len(out) == 0 {
		return nil, nil
	}
	return out[0], nil
}

// AllowGlobal lets Update, Delete, Increment and Decrement on the returned
// Builder run without a Where. It does not waive invalid predicates.
func (b Builder) AllowGlobal() Builder { return Builder{b.q.AllowGlobal()} }

// ToSQL compiles the statement Get runs, without running it: PostgreSQL $n
// placeholders and their arguments, kept apart. Pass both to Select or a
// driver; never interpolate the arguments into the text. The text is the
// PostgreSQL form even on SQLite, where Get writes LIMIT -1 before an OFFSET
// without LIMIT and leaves out locking clauses.
func (b Builder) ToSQL() (string, []any, error) {
	st, err := b.q.SelectStmt(plan.All)
	if err != nil {
		return "", nil, err
	}
	return st.SQL, st.Args, nil
}

// Get stores every matching row in *dest, a pointer to a slice; see Select for
// the mapping. An empty result stores a non-nil empty slice.
func (b Builder) Get(ctx context.Context, dest any) error {
	st, err := b.q.SelectStmt(plan.All)
	if err != nil {
		return err
	}
	slice, d, err := sliceDest(dest)
	if err != nil {
		return err
	}
	rows, err := plan.Select(ctx, st, d, false, 0)
	if err != nil {
		return err
	}
	slice.Set(rows)
	return nil
}

// First stores the first matching row in *dest, or returns ErrNotFound.
func (b Builder) First(ctx context.Context, dest any) error { return b.one(ctx, dest, plan.First) }

// Sole stores the only matching row in *dest. It returns ErrNotFound without
// rows and ErrMultipleRows with more than one.
func (b Builder) Sole(ctx context.Context, dest any) error { return b.one(ctx, dest, plan.Sole) }

func (b Builder) one(ctx context.Context, dest any, mode plan.SelectMode) error {
	st, err := b.q.SelectStmt(mode)
	if err != nil {
		return err
	}
	elem, d, err := elemDest(dest)
	if err != nil {
		return err
	}
	rows, err := plan.Select(ctx, st, d, false, 2)
	if err != nil {
		return err
	}
	if err := plan.One(rows); err != nil {
		return err
	}
	elem.Set(rows.Index(0))
	return nil
}

// Count returns the number of matching rows, ignoring order, limit, offset and projection.
func (b Builder) Count(ctx context.Context) (int64, error) { return plan.Count(ctx, b.q) }

// Exists reports whether the query returns a row, honoring limit and offset.
func (b Builder) Exists(ctx context.Context) (bool, error) { return plan.Exists(ctx, b.q) }

// Insert inserts one row. Where and the read clauses are rejected.
func (b Builder) Insert(ctx context.Context, values Values) error {
	st, err := b.q.InsertStmt(values, false)
	if err != nil {
		return err
	}
	_, err = plan.Exec(ctx, st)
	return err
}

// Update sets values on the matching rows and returns how many changed. It
// needs a Where, or AllowGlobal.
func (b Builder) Update(ctx context.Context, values Values) (int64, error) {
	st, err := b.q.UpdateStmt(values, false)
	if err != nil {
		return 0, err
	}
	return plan.Affected(ctx, st)
}

// Delete deletes the matching rows and returns how many. It needs a Where, or AllowGlobal.
func (b Builder) Delete(ctx context.Context) (int64, error) {
	st, err := b.q.DeleteStmt()
	if err != nil {
		return 0, err
	}
	return plan.Affected(ctx, st)
}

// Increment adds amount to column in one UPDATE. It needs a Where, or AllowGlobal.
func (b Builder) Increment(ctx context.Context, column string, amount int64) (int64, error) {
	return increment(ctx, b.q, column, amount)
}

// Decrement subtracts amount from column in one UPDATE.
func (b Builder) Decrement(ctx context.Context, column string, amount int64) (int64, error) {
	if amount == math.MinInt64 {
		return 0, plan.Fail(ErrInvalidQuery, "update", column, "amount out of range")
	}
	return increment(ctx, b.q, column, -amount)
}

func increment(ctx context.Context, q plan.Query, column string, amount int64) (int64, error) {
	st, err := q.IncrementStmt(column, amount, nil, false)
	if err != nil {
		return 0, err
	}
	return plan.Affected(ctx, st)
}
