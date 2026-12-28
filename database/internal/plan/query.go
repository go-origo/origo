package plan

import (
	"slices"
	"strconv"
	"strings"

	"github.com/go-origo/origo/internal/dbmeta"
)

// maxParams is PostgreSQL's limit of bind parameters per statement.
const maxParams = 65535

type lockMode uint8

const (
	lockNone lockMode = iota
	LockUpdate
	LockShare
)

type order struct {
	col  string
	desc bool
	expr *expr // a raw order, written in parentheses
}

type projKind uint8

const (
	projCol projKind = iota
	projCount
	projSum
	projRaw
)

// proj is one projected expression of a table query.
type proj struct {
	kind  projKind
	col   string
	alias string
	expr  *expr // projRaw
}

// name is the output column name of p.
func (p proj) name() string {
	if p.alias != "" {
		return p.alias
	}
	if _, c, ok := strings.Cut(p.col, "."); ok {
		return c
	}
	return p.col
}

// JoinKind is a closed join type.
type JoinKind uint8

// Join kinds.
const (
	InnerJoin JoinKind = iota + 1
	LeftJoin
	RightJoin
	CrossJoin
)

var joinSQL = [...]string{InnerJoin: " JOIN ", LeftJoin: " LEFT JOIN ", RightJoin: " RIGHT JOIN ", CrossJoin: " CROSS JOIN "}

type join struct {
	kind        JoinKind
	table       string
	left, right string
}

type union struct {
	all bool
	q   *Query
}

// Trashed selects which soft-deleted records a model query sees.
type Trashed uint8

// Trashed modes.
const (
	WithoutTrashed Trashed = iota
	WithTrashed
	OnlyTrashed
)

// Query is an immutable query over one table, optionally bound to a model.
// Every method returns a new Query; the receiver never changes, and slices are
// never appended in place, so branches built from one Query stay independent.
// The first construction error sticks and every terminal returns it.
type Query struct {
	table      string
	model      *Desc
	err        error
	proj       []proj
	distinct   bool
	joins      []join
	where      []Predicate
	filtered   bool
	groups     []string
	having     []Predicate
	orders     []order
	limit      int
	offset     int
	hasLimit   bool
	hasOffset  bool
	lock       lockMode
	skipLocked bool
	global     bool
	unions     []union
	trashed    Trashed
	counts     []string
}

// Table starts a query on table, which may be schema-qualified.
func Table(table string) Query {
	q := Query{table: table}
	if !validTable(table) {
		q.err = Fail(ErrInvalidIdentifier, "table", table, "")
	}
	return q
}

// ForModel starts a query on the table of d. A non-nil err is the descriptor
// error and sticks.
func ForModel(d *Desc, err error) Query {
	if err != nil {
		return Query{err: err}
	}
	return Query{table: d.Table, model: d}
}

func validTable(s string) bool {
	schema, table, ok := strings.Cut(s, ".")
	if !ok {
		return dbmeta.ValidIdent(s)
	}
	return dbmeta.ValidIdent(schema) && dbmeta.ValidIdent(table)
}

// Model returns the descriptor of a model query, or nil.
func (q Query) Model() *Desc { return q.model }

// Err returns the first construction error.
func (q Query) Err() error { return q.err }

// HasLimit reports the limit and whether one is set.
func (q Query) HasLimit() (int, bool) { return q.limit, q.hasLimit }

// HasOffset reports whether an offset is set.
func (q Query) HasOffset() bool { return q.hasOffset }

// Locked reports whether the query locks rows.
func (q Query) Locked() bool { return q.lock != lockNone || q.skipLocked }

// Ordered reports whether the query has an ORDER BY.
func (q Query) Ordered() bool { return len(q.orders) > 0 }

// RawOrdered reports whether an order is a raw fragment, which pagination by
// cursor and eager loads cannot seek or rank on.
func (q Query) RawOrdered() bool {
	return slices.ContainsFunc(q.orders, func(o order) bool { return o.expr != nil })
}

// Orders returns the order columns and directions; a raw order has no column.
func (q Query) Orders() ([]string, []bool) {
	cols := make([]string, len(q.orders))
	desc := make([]bool, len(q.orders))
	for i, o := range q.orders {
		cols[i], desc[i] = o.col, o.desc
	}
	return cols, desc
}

// Shaped reports whether the query groups, joins, unions or deduplicates,
// so its rows are not plain rows of its table.
func (q Query) Shaped() bool {
	return len(q.groups) > 0 || len(q.having) > 0 || len(q.unions) > 0 || q.distinct || len(q.joins) > 0
}

// Projected reports whether Select or an aggregate set the projection.
func (q Query) Projected() bool { return len(q.proj) > 0 }

// add appends to a copy, never into capacity shared with another branch.
// ponytail: copies the slice on every append (quadratic for very long chains);
// switch to linked clause blocks if profiles show chains of hundreds of calls.
func add[T any](s []T, v ...T) []T { return append(s[:len(s):len(s)], v...) }

// Fail returns q with err as its sticky error, unless it already has one.
func (q Query) Fail(err error) Query { return q.fail(err) }

func (q Query) fail(err error) Query {
	if q.err == nil {
		// A predicate's error is shared by every query using it, so the model
		// name goes on a copy.
		if e, ok := err.(*Error); ok && q.model != nil && e.Model == "" {
			c := *e
			c.Model = q.model.Name
			err = &c
		}
		q.err = err
	}
	return q
}

func baseName(table string) string {
	if i := strings.LastIndexByte(table, '.'); i >= 0 {
		return table[i+1:]
	}
	return table
}

func (q Query) base() string { return baseName(q.table) }

// column validates a column reference eagerly. A model query checks it
// against the model; a table query only checks its syntax here and its
// qualifier when compiled, since a later Join may add the table.
func (q Query) column(clause, name string) error {
	if !validColumnSyntax(name) {
		return Fail(ErrInvalidIdentifier, clause, name, "")
	}
	if q.model == nil {
		return nil
	}
	if qual, col, ok := strings.Cut(name, "."); ok {
		if qual != q.base() {
			return Fail(ErrUnknownColumn, clause, name, "its table is not part of the query")
		}
		name = col
	}
	if _, ok := q.model.Lookup(name); !ok {
		detail := ""
		if s := dbmeta.Suggest(name, q.model.Names()); s != "" {
			detail = "did you mean " + strconv.Quote(s) + "?"
		}
		return Fail(ErrUnknownColumn, clause, name, detail)
	}
	return nil
}

// whereColumn is column for a predicate with op. It refuses to compare an encrypted
// column of a model: each encryption differs, so Eq would match no row and Ne all of
// them, and the plain value would reach the database.
func (q Query) whereColumn(op Op, name string) error {
	if err := q.column("where", name); err != nil || q.model == nil || op == OpIsNull || op == OpNotNull {
		return err
	}
	i, ok := q.model.Lookup(name[strings.IndexByte(name, '.')+1:])
	if ok && q.model.Columns[i].Encrypted {
		return Fail(ErrInvalidPredicate, "where", name, "an encrypted column takes only IsNull and NotNull; to find a row by a secret, store its SHA-256 in another column")
	}
	return nil
}

// CheckColumn validates a column name for clause, with a suggestion for a
// model query.
func (q Query) CheckColumn(clause, name string) error {
	if err := q.column(clause, name); err != nil {
		return q.fail(err).err
	}
	return nil
}

// Where adds parts, joined with AND to any earlier condition.
func (q Query) Where(parts ...Predicate) Query {
	if q.err != nil {
		return q
	}
	if len(parts) == 0 {
		return q.fail(Fail(ErrInvalidPredicate, "where", "", "Where without predicates; omit the call instead"))
	}
	for _, p := range parts {
		if err := p.Err(); err != nil {
			return q.fail(err)
		}
		if err := p.columns(q.whereColumn); err != nil {
			return q.fail(err)
		}
	}
	q.where = add(q.where, parts...)
	q.filtered = true
	return q
}

// WhereImplicit adds parts that do not count as a user filter for the
// missing-Where guard of writes.
func (q Query) WhereImplicit(parts ...Predicate) Query {
	f := q.filtered
	q = q.Where(parts...)
	q.filtered = f
	return q
}

// Order adds an ORDER BY column.
func (q Query) Order(column string, desc bool) Query {
	if q.err != nil {
		return q
	}
	if err := q.column("order by", column); err != nil {
		return q.fail(err)
	}
	q.orders = add(q.orders, order{col: column, desc: desc})
	return q
}

// OrderRaw adds (e) to ORDER BY. The parentheses keep the fragment in its
// place, so the direction is desc, not text in the fragment.
func (q Query) OrderRaw(e Expr, desc bool) Query {
	if q.err != nil {
		return q
	}
	if err := e.Err(); err != nil {
		return q.fail(err)
	}
	q.orders = add(q.orders, order{expr: e.e, desc: desc})
	return q
}

// ClearOrder removes the orders, for derived queries.
func (q Query) ClearOrder() Query {
	q.orders = nil
	return q
}

// Limit replaces the row limit; Limit(0) returns no rows.
func (q Query) Limit(n int) Query {
	if n < 0 {
		return q.fail(Fail(ErrInvalidQuery, "limit", "", "negative limit"))
	}
	q.limit, q.hasLimit = n, true
	return q
}

// Offset replaces the number of rows skipped.
func (q Query) Offset(n int) Query {
	if n < 0 {
		return q.fail(Fail(ErrInvalidQuery, "offset", "", "negative offset"))
	}
	q.offset, q.hasOffset = n, true
	return q
}

// Lock selects FOR UPDATE or FOR SHARE.
func (q Query) Lock(m lockMode) Query {
	if q.lock != lockNone && q.lock != m {
		return q.fail(Fail(ErrInvalidQuery, "lock", "", "ForUpdate and ForShare conflict"))
	}
	q.lock = m
	return q
}

// SkipLocked adds SKIP LOCKED to the lock.
func (q Query) SkipLocked() Query {
	q.skipLocked = true
	return q
}

func (q Query) isAlias(name string) bool {
	for _, p := range q.proj {
		if p.alias == name {
			return true
		}
	}
	return false
}

func (q Query) addProj(p proj) Query {
	if q.err != nil {
		return q
	}
	if q.model != nil {
		return q.fail(Fail(ErrInvalidQuery, "select", p.col, "a model query selects its own columns; use a table query for projections"))
	}
	if p.kind != projRaw {
		if err := q.column("select", p.col); err != nil {
			return q.fail(err)
		}
	}
	if p.alias != "" && !dbmeta.ValidIdent(p.alias) {
		return q.fail(Fail(ErrInvalidIdentifier, "select", p.alias, "invalid alias"))
	}
	for _, o := range q.proj {
		if o.name() == p.name() {
			return q.fail(Fail(ErrInvalidQuery, "select", p.name(), "the output column is selected twice"))
		}
	}
	q.proj = add(q.proj, p)
	return q
}

// Select appends projected columns.
func (q Query) Select(cols ...string) Query {
	if q.err != nil {
		return q
	}
	if len(cols) == 0 {
		return q.fail(Fail(ErrInvalidQuery, "select", "", "Select without columns"))
	}
	for _, c := range cols {
		q = q.addProj(proj{col: c})
	}
	return q
}

// SelectAs appends column AS alias.
func (q Query) SelectAs(col, alias string) Query { return q.addProj(proj{col: col, alias: alias}) }

// SelectCount appends COUNT(col) AS alias.
func (q Query) SelectCount(col, alias string) Query {
	return q.aggregate("SelectCount", proj{kind: projCount, col: col, alias: alias})
}

// SelectSum appends SUM(col) AS alias.
func (q Query) SelectSum(col, alias string) Query {
	return q.aggregate("SelectSum", proj{kind: projSum, col: col, alias: alias})
}

// aggregate appends p, whose alias is required: without one PostgreSQL names
// the column after the function ("count", "sum"), not the name a destination
// field or Having would use.
func (q Query) aggregate(method string, p proj) Query {
	if q.err == nil && p.alias == "" {
		return q.fail(Fail(ErrInvalidQuery, "select", p.col, method+" needs an alias"))
	}
	return q.addProj(p)
}

// SelectRaw appends (e) AS alias. The alias is required: it names the
// output column.
func (q Query) SelectRaw(e Expr, alias string) Query {
	if q.err != nil {
		return q
	}
	if err := e.Err(); err != nil {
		return q.fail(err)
	}
	if alias == "" {
		return q.fail(Fail(ErrInvalidQuery, "select", "", "SelectRaw needs an alias"))
	}
	return q.addProj(proj{kind: projRaw, alias: alias, expr: e.e})
}

// Distinct selects distinct rows.
func (q Query) Distinct() Query {
	q.distinct = true
	return q
}

// Join adds a join of table on left = right; CrossJoin takes no columns.
func (q Query) Join(kind JoinKind, table, left, right string) Query {
	if q.err != nil {
		return q
	}
	if q.model != nil {
		return q.fail(Fail(ErrInvalidQuery, "join", table, "joins belong to table queries"))
	}
	if !validTable(table) {
		return q.fail(Fail(ErrInvalidIdentifier, "join", table, ""))
	}
	if kind != CrossJoin {
		for _, c := range []string{left, right} {
			if !strings.Contains(c, ".") {
				return q.fail(Fail(ErrInvalidQuery, "join", c, "join columns must be qualified with their table"))
			}
			if err := q.column("join", c); err != nil {
				return q.fail(err)
			}
		}
	}
	b := baseName(table)
	if b == q.base() || slices.ContainsFunc(q.joins, func(j join) bool { return baseName(j.table) == b }) {
		return q.fail(Fail(ErrInvalidQuery, "join", table, "the table is already part of the query"))
	}
	q.joins = add(q.joins, join{kind, table, left, right})
	return q
}

// GroupBy appends grouping columns.
func (q Query) GroupBy(cols ...string) Query {
	if q.err != nil {
		return q
	}
	if q.model != nil {
		return q.fail(Fail(ErrInvalidQuery, "group by", "", "grouping belongs to table queries"))
	}
	if len(cols) == 0 {
		return q.fail(Fail(ErrInvalidQuery, "group by", "", "GroupBy without columns"))
	}
	for _, c := range cols {
		if err := q.column("group by", c); err != nil {
			return q.fail(err)
		}
	}
	q.groups = add(q.groups, cols...)
	return q
}

// Having adds group conditions. A name that is the alias of an aggregate
// stands for the aggregate.
func (q Query) Having(parts ...Predicate) Query {
	if q.err != nil {
		return q
	}
	if q.model != nil {
		return q.fail(Fail(ErrInvalidQuery, "having", "", "grouping belongs to table queries"))
	}
	if len(parts) == 0 {
		return q.fail(Fail(ErrInvalidPredicate, "having", "", "Having without predicates"))
	}
	for _, p := range parts {
		if err := p.Err(); err != nil {
			return q.fail(err)
		}
	}
	q.having = add(q.having, parts...)
	return q
}

// Union appends other with UNION, or UNION ALL.
func (q Query) Union(other Query, all bool) Query {
	if q.err != nil {
		return q
	}
	if other.err != nil {
		return q.fail(other.err)
	}
	if q.model != nil || other.model != nil {
		return q.fail(Fail(ErrInvalidQuery, "union", "", "unions belong to table queries"))
	}
	if len(other.orders) > 0 || other.hasLimit || other.hasOffset || other.lock != lockNone || other.skipLocked || len(other.unions) > 0 {
		return q.fail(Fail(ErrInvalidQuery, "union", "", "a union branch cannot order, limit, lock or union; set them on the first query"))
	}
	q.unions = add(q.unions, union{all: all, q: &other})
	return q
}

// Trashed sets which soft-deleted records the query sees.
func (q Query) Trashed(m Trashed) Query {
	if q.err != nil {
		return q
	}
	if q.model == nil || q.model.SoftDelete < 0 {
		return q.fail(Fail(ErrInvalidQuery, "trashed", "", "the model has no model.DeletedAt column"))
	}
	if q.trashed != WithoutTrashed && q.trashed != m {
		return q.fail(Fail(ErrInvalidQuery, "trashed", "", "WithTrashed and OnlyTrashed conflict"))
	}
	q.trashed = m
	return q
}

// TrashMode returns the soft-delete mode.
func (q Query) TrashMode() Trashed { return q.trashed }

// WithCount adds the count of relation to each record.
func (q Query) WithCount(relation string) Query {
	if q.err != nil {
		return q
	}
	if q.model == nil {
		return q.fail(Fail(ErrInvalidQuery, "with count", relation, "counts belong to model queries"))
	}
	if _, err := q.model.Relation(relation); err != nil {
		return q.fail(err)
	}
	if _, ok := q.model.Count(relation); !ok {
		return q.fail(Fail(ErrInvalidModel, "with count", relation, `no field tagged model:"count=`+relation+`" receives the count`))
	}
	if !slices.Contains(q.counts, relation) {
		q.counts = add(q.counts, relation)
	}
	return q
}

// AllowGlobal waives the missing-filter check of Update and Delete on the
// returned query only. It never waives an invalid predicate.
func (q Query) AllowGlobal() Query {
	q.global = true
	return q
}

// width is the number of output columns, or 0 when unknown (SELECT *).
func (q Query) width() int {
	if q.model != nil {
		return len(q.model.Columns)
	}
	return len(q.proj)
}

// Stmt is a compiled statement. SQL is PostgreSQL; Text adapts it to the
// dialect of the connection it runs on.
type Stmt struct {
	SQL    string
	Args   []any
	NeedTx bool // a locking read, which needs a transaction
	edits  []edit
	sqlite error // why SQLite must not run it, or nil
}

// SelectMode picks the row limit a terminal applies.
type SelectMode uint8

const (
	All SelectMode = iota
	First
	Sole
)

type writer struct {
	b    strings.Builder
	args []any
	err  error
	num  [20]byte
	// qual qualifies unqualified column names, inside subqueries and joins.
	qual string
	// aggs maps aggregate aliases to their expression inside HAVING.
	aggs []proj
	// shadow is the table name alias stands for inside a correlated
	// subquery over its parent's own table; rels numbers those aliases.
	shadow, alias string
	rels          int
	edits         []edit
	sqlite        error // the first raw fragment refused on SQLite
}

func (w *writer) str(s string) { w.b.WriteString(s) }

// ident writes a validated, possibly qualified identifier, quoting each
// segment. Every identifier the library emits goes through it.
func (w *writer) ident(name string) {
	rest := name
	for first := true; ; first = false {
		seg, tail, more := strings.Cut(rest, ".")
		if !dbmeta.ValidIdent(seg) {
			w.err = Fail(ErrInvalidIdentifier, "", name, "")
			return
		}
		if !first {
			w.b.WriteByte('.')
		}
		w.b.WriteByte('"')
		w.b.WriteString(seg)
		w.b.WriteByte('"')
		if !more {
			return
		}
		rest = tail
	}
}

// col writes a column reference, qualified with w.qual when it has none.
func (w *writer) col(name string) {
	if w.aggs != nil && !strings.Contains(name, ".") {
		for _, p := range w.aggs {
			if p.alias != name || p.kind == projCol {
				continue
			}
			// The aggregate's own column is a column, never an alias:
			// SUM("total") AS "total" would otherwise recurse forever.
			aggs := w.aggs
			w.aggs = nil
			w.projExpr(p)
			w.aggs = aggs
			return
		}
	}
	if w.qual != "" && !strings.Contains(name, ".") {
		w.ident(w.qual)
		w.b.WriteByte('.')
	} else if w.shadow != "" {
		if q, c, ok := strings.Cut(name, "."); ok && q == w.shadow {
			w.ident(w.alias)
			w.b.WriteByte('.')
			name = c
		}
	}
	w.ident(name)
}

// AppendIdent appends a quoted identifier to b, for DDL.
func AppendIdent(b *strings.Builder, name string) error {
	var w writer
	w.ident(name)
	if w.err != nil {
		return w.err
	}
	b.WriteString(w.b.String())
	return nil
}

func (w *writer) arg(v any) {
	w.args = append(w.args, v)
	w.b.WriteByte('$')
	w.b.Write(strconv.AppendInt(w.num[:0], int64(len(w.args)), 10))
}

var cmpSQL = [...]string{OpEq: " = ", OpNe: " <> ", OpGT: " > ", OpGTE: " >= ", OpLT: " < ", OpLTE: " <= ", OpLike: " LIKE "}

func (w *writer) pred(p Predicate, wrap bool) {
	n := p.n
	switch n.op {
	case OpEq, OpNe, OpGT, OpGTE, OpLT, OpLTE, OpLike:
		w.col(n.col)
		w.str(cmpSQL[n.op])
		if n.other != "" {
			w.col(n.other)
		} else {
			w.arg(n.args[0])
		}
		if n.op == OpLike {
			w.str(` ESCAPE '\'`)
		}
	case OpIsNull:
		w.col(n.col)
		w.str(" IS NULL")
	case OpNotNull:
		w.col(n.col)
		w.str(" IS NOT NULL")
	case OpIn, OpNotIn:
		w.col(n.col)
		if n.op == OpIn {
			w.str(" IN (")
		} else {
			w.str(" NOT IN (")
		}
		for i, v := range n.args {
			if i > 0 {
				w.str(", ")
			}
			w.arg(v)
		}
		w.str(")")
	case OpBetween, OpNotBetween:
		w.col(n.col)
		if n.op == OpBetween {
			w.str(" BETWEEN ")
		} else {
			w.str(" NOT BETWEEN ")
		}
		w.arg(n.args[0])
		w.str(" AND ")
		w.arg(n.args[1])
	case OpAnd, OpOr:
		w.group(n.kids, n.op, wrap)
	case OpNot:
		w.str("NOT (")
		w.group(n.kids, OpAnd, false)
		w.str(")")
	case OpInQuery, OpNotInQuery:
		w.col(n.col)
		if n.op == OpInQuery {
			w.str(" IN (")
		} else {
			w.str(" NOT IN (")
		}
		w.subquery(*n.sub)
		w.str(")")
	case OpExists, OpNotExists:
		if n.op == OpNotExists {
			w.str("NOT ")
		}
		w.str("EXISTS (")
		if n.rel != nil {
			w.relSelect(*n.rel, "1")
		} else {
			w.subquery(*n.sub)
		}
		w.str(")")
	case OpRaw:
		w.str("(")
		w.rawExpr(n.expr)
		w.str(")")
	default:
		w.err = Fail(ErrInvalidPredicate, "where", "", "invalid operator")
	}
}

// subquery writes a nested SELECT with its own qualification and the shared
// argument counter.
func (w *writer) subquery(q Query) {
	qual, aggs, from := w.qual, w.aggs, w.shadow
	w.qual, w.aggs = "", nil
	if q.model != nil {
		w.qual = q.table
	}
	w.selectSQL(q, q.limit, q.hasLimit)
	w.qual, w.aggs, w.shadow = qual, aggs, from
}

// reads reports whether this SELECT binds name in its FROM or joins.
func (q Query) reads(name string) bool {
	if name == "" {
		return false
	}
	if q.base() == name {
		return true
	}
	for _, j := range q.joins {
		if baseName(j.table) == name {
			return true
		}
	}
	return false
}

func (w *writer) group(kids []Predicate, op Op, wrap bool) {
	if len(kids) == 1 {
		w.pred(kids[0], wrap)
		return
	}
	if wrap {
		w.str("(")
	}
	for i, k := range kids {
		if i > 0 {
			if op == OpOr {
				w.str(" OR ")
			} else {
				w.str(" AND ")
			}
		}
		w.pred(k, true)
	}
	if wrap {
		w.str(")")
	}
}

// conditions returns the user conditions plus the implicit soft-delete one.
func (q Query) conditions() []Predicate {
	if q.model == nil || q.model.SoftDelete < 0 || q.trashed == WithTrashed {
		return q.where
	}
	col := q.model.Columns[q.model.SoftDelete].Name
	op := OpIsNull
	if q.trashed == OnlyTrashed {
		op = OpNotNull
	}
	return add(q.where, Null(op, col))
}

func (w *writer) where(q Query) {
	conds := q.conditions()
	if len(conds) == 0 {
		return
	}
	w.str(" WHERE ")
	w.group(conds, OpAnd, false)
}

func (w *writer) columns(cols []string) {
	for i, c := range cols {
		if i > 0 {
			w.str(", ")
		}
		w.col(c)
	}
}

func (w *writer) stmt(needTx bool) (Stmt, error) {
	if w.err != nil {
		return Stmt{}, w.err
	}
	if len(w.args) > maxParams {
		return Stmt{}, Fail(ErrInvalidQuery, "", "", "more than 65535 bind parameters")
	}
	return Stmt{SQL: w.b.String(), Args: w.args, NeedTx: needTx, edits: w.edits, sqlite: w.sqlite}, nil
}

func (w *writer) projExpr(p proj) {
	switch p.kind {
	case projCount:
		w.str("COUNT(")
		w.col(p.col)
		w.str(")")
	case projSum:
		w.str("SUM(")
		w.col(p.col)
		w.str(")")
	case projRaw:
		w.str("(")
		w.rawExpr(p.expr)
		w.str(")")
	default:
		w.col(p.col)
	}
}

// CountAlias is the result label of a WithCount relation.
func CountAlias(relation string) string { return "origo_count_" + relation }

// projection writes the selected expressions: a model's columns in
// descriptor order plus requested counts, the Select list, or *.
func (w *writer) projection(q Query) {
	if q.model != nil {
		w.columns(q.model.Names())
		for _, r := range q.counts {
			rel, err := q.model.Relation(r)
			if err != nil {
				w.err = err
				return
			}
			w.str(", (")
			qual := w.qual
			w.relSelect(rel, "COUNT(*)")
			w.qual = qual
			w.str(") AS ")
			w.ident(CountAlias(r))
		}
		return
	}
	if len(q.proj) == 0 {
		w.str("*")
		return
	}
	for i, p := range q.proj {
		if i > 0 {
			w.str(", ")
		}
		w.projExpr(p)
		if p.alias != "" {
			w.str(" AS ")
			w.ident(p.alias)
		}
	}
}

// relSelect writes SELECT what FROM the related records of rel, correlated
// with the enclosing query, with the child's conditions.
func (w *writer) relSelect(rel Rel, what string) {
	qual, from, alias := w.qual, w.shadow, w.alias
	parent := rel.Parent
	if qual != "" {
		parent = qual
	}
	c := rel.Child
	name := c.table
	w.str("SELECT ")
	w.str(what)
	w.str(" FROM ")
	w.ident(c.table)
	w.shadow = ""
	// A child over its parent's own table (a self relation) would shadow
	// the parent, and the correlation would compare the child with itself.
	if baseName(c.table) == baseName(parent) {
		w.rels++
		name = "origo_r" + strconv.Itoa(w.rels)
		w.str(" AS ")
		w.ident(name)
		w.shadow, w.alias = c.base(), name
	}
	if rel.Pivot != "" {
		w.str(" JOIN ")
		w.ident(rel.Pivot)
		w.str(" ON ")
		w.ident(rel.Pivot + "." + rel.PivotRelated)
		w.str(" = ")
		w.ident(name + "." + rel.ChildKey)
		w.str(" WHERE ")
		w.ident(rel.Pivot + "." + rel.PivotOwner)
	} else {
		w.str(" WHERE ")
		w.ident(name + "." + rel.ChildKey)
	}
	w.str(" = ")
	w.ident(parent + "." + rel.ParentKey)
	w.qual = name
	if conds := c.conditions(); len(conds) > 0 {
		w.str(" AND ")
		w.group(conds, OpAnd, true)
	}
	w.qual, w.shadow, w.alias = qual, from, alias
}

// check validates column qualifiers of a table query against its tables and
// those of enclosing queries, and requires qualified names with joins.
func (q Query) check(outer []string) error {
	if q.err != nil {
		return q.err
	}
	sources := append(slices.Clip(outer), q.base())
	if q.model != nil {
		// Model columns were checked when added; nested table subqueries
		// and relationship children still need their own check.
		for _, p := range q.where {
			if err := p.walk(func(string) error { return nil }, func(sub Query) error { return sub.check(sources) }); err != nil {
				return err
			}
		}
		return nil
	}
	for _, j := range q.joins {
		sources = append(sources, baseName(j.table))
	}
	joined := len(q.joins) > 0
	ref := func(clause, name string, aliasOK bool) error {
		qual, _, ok := strings.Cut(name, ".")
		if !ok {
			if joined && (!aliasOK || !q.isAlias(name)) {
				return Fail(ErrInvalidQuery, clause, name, "qualify columns in a query with joins")
			}
			return nil
		}
		if !slices.Contains(sources, qual) {
			return Fail(ErrUnknownColumn, clause, name, "its table is not part of the query")
		}
		return nil
	}
	var err error
	walk := func(clause string, ps []Predicate, aliasOK bool) {
		for _, p := range ps {
			if err == nil {
				err = p.walk(func(c string) error { return ref(clause, c, aliasOK) }, func(sub Query) error { return sub.check(sources) })
			}
		}
	}
	for _, p := range q.proj {
		if err == nil && p.kind != projRaw {
			err = ref("select", p.col, false)
		}
	}
	for _, j := range q.joins {
		if j.kind != CrossJoin && err == nil {
			if err = ref("join", j.left, false); err == nil {
				err = ref("join", j.right, false)
			}
		}
	}
	walk("where", q.where, false)
	for _, g := range q.groups {
		if err == nil {
			err = ref("group by", g, false)
		}
	}
	walk("having", q.having, true)
	for _, o := range q.orders {
		if err == nil {
			if o.expr != nil {
				if len(q.unions) > 0 {
					err = Fail(ErrInvalidQuery, "order by", "", "a union orders by output columns, not raw expressions")
				}
				continue
			}
			if len(q.unions) > 0 && (strings.Contains(o.col, ".") || !q.outputs(o.col)) {
				err = Fail(ErrInvalidQuery, "order by", o.col, "a union orders by output columns")
			} else {
				err = ref("order by", o.col, true)
			}
		}
	}
	for _, u := range q.unions {
		if err == nil {
			if w, uw := q.width(), u.q.width(); w != 0 && uw != 0 && w != uw {
				err = Fail(ErrInvalidQuery, "union", "", "the branches select a different number of columns")
			} else {
				err = u.q.check(outer)
			}
		}
	}
	return err
}

// Outputs reports whether the result has column, possibly qualified.
func (q Query) Outputs(column string) bool {
	if _, c, ok := strings.Cut(column, "."); ok {
		column = c
	}
	return q.outputs(column)
}

// outputs reports whether name is an output column of the projection.
func (q Query) outputs(name string) bool {
	if len(q.proj) == 0 {
		return true // SELECT *: the database decides
	}
	for _, p := range q.proj {
		if p.name() == name {
			return true
		}
	}
	return false
}

// walk visits the columns of p and the subqueries it contains.
func (p Predicate) walk(col func(string) error, sub func(Query) error) error {
	n := p.n
	if n.col != "" {
		if err := col(n.col); err != nil {
			return err
		}
	}
	if n.other != "" {
		if err := col(n.other); err != nil {
			return err
		}
	}
	if n.sub != nil {
		if err := sub(*n.sub); err != nil {
			return err
		}
	}
	if n.rel != nil {
		if err := sub(n.rel.Child); err != nil {
			return err
		}
	}
	for _, k := range n.kids {
		if err := k.walk(col, sub); err != nil {
			return err
		}
	}
	return nil
}

func (w *writer) from(q Query) {
	w.str(" FROM ")
	w.ident(q.table)
	for _, j := range q.joins {
		w.str(joinSQL[j.kind])
		w.ident(j.table)
		if j.kind != CrossJoin {
			w.str(" ON ")
			w.col(j.left)
			w.str(" = ")
			w.col(j.right)
		}
	}
}

// core writes SELECT ... FROM ... WHERE ... GROUP BY ... HAVING, without
// order, limit or unions.
func (w *writer) core(q Query) {
	w.str("SELECT ")
	if q.distinct {
		w.str("DISTINCT ")
	}
	w.projection(q)
	w.from(q)
	w.where(q)
	for i, g := range q.groups {
		if i == 0 {
			w.str(" GROUP BY ")
		} else {
			w.str(", ")
		}
		w.col(g)
	}
	if len(q.having) > 0 {
		w.str(" HAVING ")
		w.aggs = q.proj
		w.group(q.having, OpAnd, false)
		w.aggs = nil
	}
}

func (w *writer) orderBy(q Query) {
	for i, o := range q.orders {
		if i == 0 {
			w.str(" ORDER BY ")
		} else {
			w.str(", ")
		}
		if o.expr != nil {
			w.str("(")
			w.rawExpr(o.expr)
			w.str(")")
		} else {
			w.col(o.col)
		}
		if o.desc {
			w.str(" DESC")
		}
	}
}

func (w *writer) selectSQL(q Query, limit int, hasLimit bool) {
	// Each UNION branch has its own FROM scope. Only a local binding
	// can hide the correlated child in that branch.
	outer := w.shadow
	if q.reads(outer) {
		w.shadow = ""
	}
	w.core(q)
	for _, u := range q.unions {
		w.shadow = outer
		if u.q.reads(outer) {
			w.shadow = ""
		}
		if u.all {
			w.str(" UNION ALL ")
		} else {
			w.str(" UNION ")
		}
		w.core(*u.q)
	}
	w.orderBy(q)
	w.shadow = outer
	w.limitOffset(limit, hasLimit, q.offset, q.hasOffset)
	// SQLite has no row locks: its transactions begin IMMEDIATE, holding the
	// database's write lock until they end, which no other writer can take
	// meanwhile, so no row the transaction read can change under it. A
	// locking read still needs a transaction (Stmt.NeedTx).
	at := w.b.Len()
	switch q.lock {
	case LockUpdate:
		w.str(" FOR UPDATE")
	case LockShare:
		w.str(" FOR SHARE")
	}
	if q.skipLocked {
		w.str(" SKIP LOCKED")
	}
	if w.b.Len() > at {
		w.sqliteEdit(at, "")
	}
}

// limitOffset writes LIMIT and OFFSET. SQLite takes OFFSET only after a
// LIMIT, where -1 means none.
func (w *writer) limitOffset(limit int, hasLimit bool, offset int, hasOffset bool) {
	if hasLimit {
		w.str(" LIMIT ")
		w.arg(limit)
	}
	if hasOffset {
		if !hasLimit {
			w.sqliteEdit(w.b.Len(), " LIMIT -1")
		}
		w.str(" OFFSET ")
		w.arg(offset)
	}
}

func (q Query) readable() error {
	if err := q.check(nil); err != nil {
		return q.fail(err).err
	}
	if q.skipLocked && q.lock == lockNone {
		return q.fail(Fail(ErrInvalidQuery, "lock", "", "SkipLocked needs ForUpdate or ForShare")).err
	}
	if q.lock != lockNone && (len(q.unions) > 0 || len(q.groups) > 0 || q.distinct) {
		return q.fail(Fail(ErrInvalidQuery, "lock", "", "a grouped, distinct or union query cannot lock rows")).err
	}
	return nil
}

// SelectStmt compiles a SELECT for mode.
func (q Query) SelectStmt(mode SelectMode) (Stmt, error) {
	if err := q.readable(); err != nil {
		return Stmt{}, err
	}
	limit, hasLimit := q.limit, q.hasLimit
	switch mode {
	case First:
		if !hasLimit || limit > 1 {
			limit, hasLimit = 1, true
		}
	case Sole:
		if hasLimit && limit < 2 {
			return Stmt{}, q.fail(Fail(ErrInvalidQuery, "limit", "", "Sole needs a limit of at least 2 to detect duplicates")).err
		}
		limit, hasLimit = 2, true
	}
	var w writer
	w.b.Grow(128)
	w.selectSQL(q, limit, hasLimit)
	return w.stmt(q.lock != lockNone)
}

// derived reports whether counting needs a derived table.
func (q Query) derived() bool {
	return len(q.groups) > 0 || len(q.having) > 0 || len(q.unions) > 0 || q.distinct
}

// CountStmt counts the matching rows, ignoring projection, order, limit and
// offset; grouped, distinct and union queries count their result rows.
func (q Query) CountStmt() (Stmt, error) {
	if err := q.readable(); err != nil {
		return Stmt{}, err
	}
	if q.lock != lockNone {
		return Stmt{}, q.fail(Fail(ErrInvalidQuery, "lock", "", "Count cannot lock rows")).err
	}
	var w writer
	if q.derived() {
		w.str("SELECT COUNT(*) FROM (")
		c := q
		c.orders, c.hasLimit, c.hasOffset = nil, false, false
		w.selectSQL(c, 0, false)
		w.str(") AS \"origo_count\"")
		return w.stmt(false)
	}
	w.str("SELECT COUNT(*)")
	w.from(q)
	w.where(q)
	return w.stmt(false)
}

// ExistsStmt reports whether the query returns a row, honoring limit and offset.
func (q Query) ExistsStmt() (Stmt, error) {
	if err := q.readable(); err != nil {
		return Stmt{}, err
	}
	if q.lock != lockNone {
		return Stmt{}, q.fail(Fail(ErrInvalidQuery, "lock", "", "Exists cannot lock rows")).err
	}
	var w writer
	w.str("SELECT EXISTS (")
	if q.derived() || q.model != nil && len(q.counts) > 0 {
		c := q
		c.orders, c.counts = nil, nil
		w.selectSQL(c, q.limit, q.hasLimit)
	} else {
		w.str("SELECT 1")
		w.from(q)
		w.where(q)
		w.limitOffset(q.limit, q.hasLimit, q.offset, q.hasOffset)
	}
	w.str(")")
	return w.stmt(false)
}

// AggregateStmt compiles SELECT SUM(col) over the filtered rows.
func (q Query) AggregateStmt(col string) (Stmt, error) {
	if err := q.readable(); err != nil {
		return Stmt{}, err
	}
	if q.derived() || q.hasLimit || q.hasOffset || q.lock != lockNone || len(q.proj) > 0 {
		return Stmt{}, q.fail(Fail(ErrInvalidQuery, "sum", col, "Sum takes a plain filtered query without projection, grouping, limit, offset or lock")).err
	}
	if err := q.column("sum", col); err != nil {
		return Stmt{}, q.fail(err).err
	}
	c := q
	c.proj = []proj{{kind: projSum, col: col}}
	if err := c.check(nil); err != nil {
		return Stmt{}, q.fail(err).err
	}
	var w writer
	w.core(c)
	return w.stmt(false)
}

// mutation rejects clauses a write would otherwise ignore.
func (q Query) mutation(op string) error {
	if q.err != nil {
		return q.err
	}
	switch {
	case len(q.proj) > 0 || q.distinct || len(q.counts) > 0:
		return q.fail(Fail(ErrInvalidQuery, op, "", "projections do not apply to writes")).err
	case len(q.joins) > 0 || len(q.groups) > 0 || len(q.having) > 0 || len(q.unions) > 0:
		return q.fail(Fail(ErrInvalidQuery, op, "", "joins, grouping and unions do not apply to writes")).err
	case len(q.orders) > 0 || q.hasLimit || q.hasOffset:
		return q.fail(Fail(ErrInvalidQuery, op, "", "order, limit and offset do not apply to writes")).err
	case q.lock != lockNone || q.skipLocked:
		return q.fail(Fail(ErrInvalidQuery, op, "", "locks do not apply to writes")).err
	}
	if err := q.check(nil); err != nil {
		return q.fail(err).err
	}
	if op != "insert" && !q.filtered && !q.global {
		return q.fail(Fail(ErrMissingWhere, op, "", "add a Where, or AllowGlobal to write every row")).err
	}
	return nil
}

// SortedKeys validates the keys of values as columns and sorts them.
func (q Query) SortedKeys(op string, values map[string]any) ([]string, error) {
	if len(values) == 0 {
		return nil, q.fail(Fail(ErrInvalidQuery, op, "", "no values")).err
	}
	keys := make([]string, 0, len(values))
	for k, v := range values {
		if !dbmeta.ValidIdent(k) {
			return nil, q.fail(Fail(ErrInvalidIdentifier, op, k, "")).err
		}
		if err := q.column(op, k); err != nil {
			return nil, q.fail(err).err
		}
		switch v.(type) {
		case Predicate, Column:
			return nil, q.fail(Fail(ErrInvalidQuery, op, k, "a predicate or column is not a value")).err
		}
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys, nil
}

func (w *writer) returning(q Query, returning bool) {
	if returning {
		w.str(" RETURNING ")
		w.columns(q.model.Names())
	}
}

// Insert describes an INSERT.
type Insert struct {
	Cols []string
	Rows [][]any
	// Returning refreshes model rows with RETURNING.
	Returning bool
	// Conflict lists the ON CONFLICT target columns; with no Update the
	// conflicting row is skipped (DO NOTHING).
	Conflict []string
	// Update lists the columns set from EXCLUDED on conflict.
	Update []string
	// Also sets columns to values on conflict, such as updated_at.
	Also map[string]any
	// DoNothing skips any conflicting row, with no target.
	DoNothing bool
}

// InsertStmt inserts one row of values, in sorted column order.
func (q Query) InsertStmt(values map[string]any, returning bool) (Stmt, error) {
	if err := q.mutation("insert"); err != nil {
		return Stmt{}, err
	}
	keys, err := q.SortedKeys("insert", values)
	if err != nil {
		return Stmt{}, err
	}
	row := make([]any, len(keys))
	for i, k := range keys {
		row[i] = values[k]
	}
	return q.InsertRows(Insert{Cols: keys, Rows: [][]any{row}, Returning: returning})
}

// InsertRows compiles a multi-row INSERT, with an optional ON CONFLICT clause.
func (q Query) InsertRows(in Insert) (Stmt, error) {
	if err := q.mutation("insert"); err != nil {
		return Stmt{}, err
	}
	if len(q.where) > 0 {
		return Stmt{}, q.fail(Fail(ErrInvalidQuery, "insert", "", "Where does not apply to Insert")).err
	}
	if len(in.Cols) == 0 || len(in.Rows) == 0 {
		return Stmt{}, q.fail(Fail(ErrInvalidQuery, "insert", "", "no values")).err
	}
	for _, c := range slices.Concat(in.Cols, in.Conflict, in.Update) {
		if !dbmeta.ValidIdent(c) {
			return Stmt{}, q.fail(Fail(ErrInvalidIdentifier, "insert", c, "")).err
		}
		if err := q.column("insert", c); err != nil {
			return Stmt{}, q.fail(err).err
		}
	}
	if len(in.Update) > 0 && len(in.Conflict) == 0 {
		return Stmt{}, q.fail(Fail(ErrInvalidQuery, "upsert", "", "an upsert needs conflict columns")).err
	}
	var w writer
	w.str("INSERT INTO ")
	w.ident(q.table)
	w.str(" (")
	w.columns(in.Cols)
	w.str(") VALUES ")
	for r, row := range in.Rows {
		if len(row) != len(in.Cols) {
			return Stmt{}, Fail(ErrInvalidQuery, "insert", "", "rows have different widths")
		}
		if r > 0 {
			w.str(", ")
		}
		w.str("(")
		for i, v := range row {
			if i > 0 {
				w.str(", ")
			}
			w.arg(v)
		}
		w.str(")")
	}
	switch {
	case len(in.Conflict) > 0:
		w.str(" ON CONFLICT (")
		w.columns(in.Conflict)
		w.str(")")
		if len(in.Update) == 0 {
			w.str(" DO NOTHING")
			break
		}
		w.str(" DO UPDATE SET ")
		for i, c := range in.Update {
			if i > 0 {
				w.str(", ")
			}
			w.ident(c)
			w.str(" = EXCLUDED.")
			w.ident(c)
		}
		also := slices.Sorted(func(yield func(string) bool) {
			for k := range in.Also {
				if !yield(k) {
					return
				}
			}
		})
		for _, k := range also {
			w.str(", ")
			w.ident(k)
			w.str(" = ")
			w.arg(in.Also[k])
		}
	case in.DoNothing:
		w.str(" ON CONFLICT DO NOTHING")
	}
	w.returning(q, in.Returning)
	return w.stmt(false)
}

// UpdateStmt sets values, in sorted column order, on the filtered rows.
func (q Query) UpdateStmt(values map[string]any, returning bool) (Stmt, error) {
	if err := q.mutation("update"); err != nil {
		return Stmt{}, err
	}
	keys, err := q.SortedKeys("update", values)
	if err != nil {
		return Stmt{}, err
	}
	var w writer
	w.str("UPDATE ")
	w.ident(q.table)
	w.str(" SET ")
	for i, k := range keys {
		if i > 0 {
			w.str(", ")
		}
		w.ident(k)
		w.str(" = ")
		w.arg(values[k])
	}
	w.where(q)
	w.returning(q, returning)
	return w.stmt(false)
}

// IncrementStmt adds amount to column in one atomic UPDATE, also setting
// extra (such as updated_at).
func (q Query) IncrementStmt(column string, amount int64, extra map[string]any, returning bool) (Stmt, error) {
	if err := q.mutation("update"); err != nil {
		return Stmt{}, err
	}
	if !dbmeta.ValidIdent(column) {
		return Stmt{}, q.fail(Fail(ErrInvalidIdentifier, "update", column, "")).err
	}
	if err := q.column("update", column); err != nil {
		return Stmt{}, q.fail(err).err
	}
	var keys []string
	if len(extra) > 0 {
		var err error
		if keys, err = q.SortedKeys("update", extra); err != nil {
			return Stmt{}, err
		}
	}
	var w writer
	w.str("UPDATE ")
	w.ident(q.table)
	w.str(" SET ")
	w.ident(column)
	w.str(" = ")
	w.ident(column)
	w.str(" + ")
	w.arg(amount)
	for _, k := range keys {
		w.str(", ")
		w.ident(k)
		w.str(" = ")
		w.arg(extra[k])
	}
	w.where(q)
	w.returning(q, returning)
	return w.stmt(false)
}

// DeleteStmt deletes the filtered rows.
func (q Query) DeleteStmt() (Stmt, error) {
	if err := q.mutation("delete"); err != nil {
		return Stmt{}, err
	}
	var w writer
	w.str("DELETE FROM ")
	w.ident(q.table)
	w.where(q)
	return w.stmt(false)
}
