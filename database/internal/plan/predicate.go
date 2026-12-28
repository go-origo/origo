package plan

import (
	"reflect"
	"strings"

	"github.com/go-origo/origo/internal/dbmeta"
)

// Op is a closed predicate operator.
type Op uint8

const (
	opInvalid Op = iota
	OpEq
	OpNe
	OpGT
	OpGTE
	OpLT
	OpLTE
	OpIsNull
	OpNotNull
	OpIn
	OpNotIn
	OpBetween
	OpNotBetween
	OpLike
	OpAnd
	OpOr
	OpNot
	OpInQuery
	OpNotInQuery
	OpExists
	OpNotExists
	OpRaw
)

// MaxDepth bounds predicate nesting, so compiling never recurses unboundedly.
const MaxDepth = 64

// maxNodes bounds the total size of one predicate tree.
const maxNodes = 10000

// Predicate is an immutable condition. Its zero value is invalid.
type Predicate struct{ n *node }

type node struct {
	op    Op
	col   string // left column
	other string // right column of a column comparison
	args  []any
	kids  []Predicate
	sub   *Query // InQuery and Exists
	rel   *Rel   // a relationship EXISTS of a model query
	expr  *expr  // a raw fragment
	err   error
	depth int
	size  int
}

// Sub builds column IN (sub) or NOT IN, or EXISTS (sub) or NOT EXISTS when
// column is "". An IN subquery must select exactly one column.
func Sub(op Op, column string, sub Query) Predicate {
	if op == OpInQuery || op == OpNotInQuery {
		if err := checkName(column); err != nil {
			return invalid(err)
		}
	}
	if err := sub.err; err != nil {
		return invalid(err)
	}
	if (op == OpInQuery || op == OpNotInQuery) && sub.width() != 1 {
		return invalid(Fail(ErrInvalidQuery, "where", column, "an IN subquery must select exactly one column"))
	}
	if sub.lock != lockNone || sub.skipLocked {
		return invalid(Fail(ErrInvalidQuery, "where", column, "a subquery cannot lock rows"))
	}
	return Predicate{&node{op: op, col: column, sub: &sub, depth: 1, size: 1}}
}

// RelExists builds EXISTS (or NOT EXISTS) over the related records of rel
// matching the child query's conditions.
func RelExists(not bool, rel Rel) Predicate {
	if err := rel.Child.err; err != nil {
		return invalid(err)
	}
	op := OpExists
	if not {
		op = OpNotExists
	}
	return Predicate{&node{op: op, rel: &rel, depth: 1, size: 1}}
}

// Column names a column on the right side of a comparison.
type Column struct{ name string }

// Col returns a Column.
func Col(name string) Column { return Column{name} }

func invalid(err error) Predicate { return Predicate{&node{err: err, depth: 1, size: 1}} }

func checkName(name string) error {
	if !validColumnSyntax(name) {
		return Fail(ErrInvalidIdentifier, "where", name, "")
	}
	return nil
}

// validColumnSyntax accepts column or qualifier.column.
func validColumnSyntax(name string) bool {
	q, c, ok := strings.Cut(name, ".")
	if !ok {
		return dbmeta.ValidIdent(name)
	}
	return dbmeta.ValidIdent(q) && dbmeta.ValidIdent(c)
}

// checkValue rejects values a comparison cannot bind unambiguously and copies
// byte slices so later changes by the caller cannot alter the query.
func checkValue(v any) (any, error) {
	switch x := v.(type) {
	case nil:
		return nil, Fail(ErrInvalidPredicate, "where", "", "nil value; use IsNull or NotNull")
	case Predicate:
		return nil, Fail(ErrInvalidPredicate, "where", "", "a predicate is not a value")
	case Column:
		return nil, Fail(ErrInvalidPredicate, "where", "", "a column is only allowed as the right side of a comparison")
	case []byte:
		return append([]byte(nil), x...), nil
	}
	rv := reflect.ValueOf(v)
	switch rv.Kind() {
	case reflect.Pointer, reflect.Map, reflect.Slice, reflect.Interface, reflect.Func, reflect.Chan:
		if rv.IsNil() {
			return nil, Fail(ErrInvalidPredicate, "where", "", "typed nil value; use IsNull or NotNull")
		}
	}
	return v, nil
}

// Compare builds column op value, or a column comparison when value is a Column.
func Compare(op Op, column string, value any) Predicate {
	if err := checkName(column); err != nil {
		return invalid(err)
	}
	if c, ok := value.(Column); ok {
		if err := checkName(c.name); err != nil {
			return invalid(err)
		}
		return Predicate{&node{op: op, col: column, other: c.name, depth: 1, size: 1}}
	}
	v, err := checkValue(value)
	if err != nil {
		return invalid(err)
	}
	return Predicate{&node{op: op, col: column, args: []any{v}, depth: 1, size: 1}}
}

// Null builds IS NULL or IS NOT NULL.
func Null(op Op, column string) Predicate {
	if err := checkName(column); err != nil {
		return invalid(err)
	}
	return Predicate{&node{op: op, col: column, depth: 1, size: 1}}
}

// List builds IN or NOT IN; values is owned by the predicate.
func List(op Op, column string, values []any) Predicate {
	if err := checkName(column); err != nil {
		return invalid(err)
	}
	if len(values) == 0 {
		return invalid(Fail(ErrInvalidPredicate, "where", column, "empty IN list"))
	}
	for i, v := range values {
		c, err := checkValue(v)
		if err != nil {
			return invalid(err)
		}
		values[i] = c
	}
	return Predicate{&node{op: op, col: column, args: values, depth: 1, size: 1}}
}

// Range builds BETWEEN or NOT BETWEEN with inclusive bounds.
func Range(op Op, column string, low, high any) Predicate {
	if err := checkName(column); err != nil {
		return invalid(err)
	}
	l, err := checkValue(low)
	if err != nil {
		return invalid(err)
	}
	h, err := checkValue(high)
	if err != nil {
		return invalid(err)
	}
	return Predicate{&node{op: op, col: column, args: []any{l, h}, depth: 1, size: 1}}
}

// Like builds a LIKE with backslash as the escape character.
func Like(column, pattern string) Predicate { return Compare(OpLike, column, pattern) }

// EscapeLike escapes \, % and _ so s matches literally inside a LIKE pattern.
func EscapeLike(s string) string {
	if !strings.ContainsAny(s, `\%_`) {
		return s
	}
	var b strings.Builder
	b.Grow(len(s) + 4)
	for i := 0; i < len(s); i++ {
		if c := s[i]; c == '\\' || c == '%' || c == '_' {
			b.WriteByte('\\')
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

// Group builds AND, OR or NOT over parts, which it copies.
func Group(op Op, parts []Predicate) Predicate {
	if len(parts) == 0 {
		return invalid(Fail(ErrInvalidPredicate, "where", "", "empty group"))
	}
	depth, size := 0, 1
	for _, p := range parts {
		if p.n == nil {
			return invalid(Fail(ErrInvalidPredicate, "where", "", "zero Predicate"))
		}
		if p.n.err != nil {
			return invalid(p.n.err)
		}
		depth = max(depth, p.n.depth)
		size += p.n.size
	}
	if depth+1 > MaxDepth {
		return invalid(Fail(ErrInvalidPredicate, "where", "", "predicate nested too deeply"))
	}
	if size > maxNodes {
		return invalid(Fail(ErrInvalidPredicate, "where", "", "predicate too large"))
	}
	return Predicate{&node{op: op, kids: append([]Predicate(nil), parts...), depth: depth + 1, size: size}}
}

// Err returns the construction error of p, or the error of a zero p.
func (p Predicate) Err() error {
	if p.n == nil {
		return Fail(ErrInvalidPredicate, "where", "", "zero Predicate")
	}
	return p.n.err
}

// columns calls f for each column p names in its own query and the operator it is
// under, stopping at the first error. Subqueries checked their own columns when built.
func (p Predicate) columns(f func(op Op, column string) error) error {
	if p.n.col != "" {
		if err := f(p.n.op, p.n.col); err != nil {
			return err
		}
	}
	if p.n.other != "" {
		if err := f(p.n.op, p.n.other); err != nil {
			return err
		}
	}
	for _, k := range p.n.kids {
		if err := k.columns(f); err != nil {
			return err
		}
	}
	return nil
}
