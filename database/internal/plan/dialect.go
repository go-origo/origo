package plan

import (
	"context"
	"strings"
)

// Dialect identifies the SQL a connection speaks.
type Dialect uint8

// Dialects. The compiler writes PostgreSQL; Stmt.Text adapts a statement to
// SQLite, whose syntax differs in the few places an edit records.
const (
	Postgres Dialect = iota + 1
	SQLite
)

// Known reports whether d is a dialect the module speaks.
func (d Dialect) Known() bool { return d == Postgres || d == SQLite }

// String names the dialect.
func (d Dialect) String() string {
	switch d {
	case Postgres:
		return "postgres"
	case SQLite:
		return "sqlite"
	}
	return "unknown"
}

// MaxParams is the limit of bind parameters of one statement:
// SQLITE_MAX_VARIABLE_NUMBER is 32766 by default, PostgreSQL's limit 65535.
func (d Dialect) MaxParams() int {
	if d == SQLite {
		return 32766
	}
	return maxParams
}

// DialectOf returns the dialect of the connection of ctx, or Postgres when
// ctx has none, in which case the statement fails when it runs. Package db
// sets it.
var DialectOf = func(context.Context) Dialect { return Postgres }

// edit replaces SQL[at:end] with sqlite when the statement runs on SQLite.
type edit struct {
	at, end int
	sqlite  string
}

// Text returns the SQL of s for d.
func (s Stmt) Text(d Dialect) string {
	if d != SQLite || len(s.edits) == 0 {
		return s.SQL
	}
	var b strings.Builder
	b.Grow(len(s.SQL) + 16)
	prev := 0
	for _, e := range s.edits {
		b.WriteString(s.SQL[prev:e.at])
		b.WriteString(e.sqlite)
		prev = e.end
	}
	b.WriteString(s.SQL[prev:])
	return b.String()
}

// sqliteEdit records that SQLite replaces what the writer wrote since at.
func (w *writer) sqliteEdit(at int, sqlite string) {
	w.edits = append(w.edits, edit{at: at, end: w.b.Len(), sqlite: sqlite})
}
