package plan

import "context"

// Written is told, when set, of the record that a write of package model
// created, changed, deleted or restored, or of all those of a CreateMany, once
// the write succeeded. It gets the context of the caller: inside a transaction
// of the caller the write may still roll back. columns are the columns an
// update wrote, nil for any other write. Bulk writes do not call it. Package
// search, a module of its own, sets it.
var Written func(ctx context.Context, d *Desc, keys []any, columns []string)

// Comparison is a condition of one column: Args has no value for a null test,
// two for a range and any number for a list.
type Comparison struct {
	Op     Op
	Column string
	Args   []any
}

// Comparisons returns the comparisons that p joins with AND, and false when p
// has anything else, such as OR, LIKE, a column comparison or raw SQL.
func (p Predicate) Comparisons() ([]Comparison, bool) {
	if p.n == nil || p.n.err != nil || p.n.other != "" {
		return nil, false
	}
	switch p.n.op {
	case OpEq, OpNe, OpGT, OpGTE, OpLT, OpLTE, OpIsNull, OpNotNull, OpIn, OpNotIn, OpBetween:
		return []Comparison{{p.n.op, p.n.col, p.n.args}}, true
	case OpAnd:
		var out []Comparison
		for _, k := range p.n.kids {
			c, ok := k.Comparisons()
			if !ok {
				return nil, false
			}
			out = append(out, c...)
		}
		return out, true
	}
	return nil, false
}
