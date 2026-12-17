// Package plan is the shared engine of package db and package model: closed
// predicate nodes, immutable queries, the SQL compiler, struct descriptors and
// the row scanner. It does no I/O of its own; package db supplies a Session
// through Acquire. Being internal, it lets both packages share the private
// representation without exporting it to applications.
package plan

import (
	"database/sql"
	"strconv"
	"strings"
)

// kind is a stable error category.
type kind struct {
	msg  string
	wrap error
}

func (k *kind) Error() string { return "db: " + k.msg }
func (k *kind) Unwrap() error { return k.wrap }

// Error categories. Match them with errors.Is.
var (
	ErrNotConfigured     error = &kind{msg: "database not configured"}
	ErrUnknownConnection error = &kind{msg: "unknown connection"}
	ErrClosed            error = &kind{msg: "database closed"}
	ErrInvalidModel      error = &kind{msg: "invalid model"}
	ErrUnknownColumn     error = &kind{msg: "unknown column"}
	ErrUnknownRelation   error = &kind{msg: "unknown relation"}
	ErrInvalidIdentifier error = &kind{msg: "invalid identifier"}
	ErrInvalidPredicate  error = &kind{msg: "invalid predicate"}
	ErrInvalidQuery      error = &kind{msg: "invalid query"}
	ErrMissingWhere      error = &kind{msg: "missing where"}
	ErrNotFound          error = &kind{msg: "not found", wrap: sql.ErrNoRows}
	ErrMultipleRows      error = &kind{msg: "multiple rows"}
	ErrUnsupported       error = &kind{msg: "unsupported"}
	ErrTransactionEnded  error = &kind{msg: "transaction ended"}
	ErrConflict          error = &kind{msg: "conflict"}
)

// Error is a database error with structured context. Error() never contains
// bound values, URLs or driver messages; the driver error stays reachable with
// errors.As for code that inspects it on purpose.
type Error struct {
	// Kind is one of the Err categories, or nil for a failure the database
	// reported without a category.
	Kind error
	// Model is the Go model type, when there is one.
	Model string
	// Clause names where the problem is, such as "where" or "order by".
	Clause string
	// Name is the column, relation or field concerned, truncated.
	Name string
	// Detail is a fixed, value-free explanation.
	Detail string
	// SQLState is the SQLSTATE code the database reported, if any.
	SQLState string
	cause    error
}

func (e *Error) Error() string {
	var b strings.Builder
	b.WriteString("db: ")
	if e.Model != "" {
		b.WriteString(e.Model)
		b.WriteString(": ")
	}
	if e.Clause != "" {
		b.WriteString(e.Clause)
		b.WriteString(": ")
	}
	if k, ok := e.Kind.(*kind); ok {
		b.WriteString(k.msg)
	} else {
		b.WriteString("database error")
	}
	if e.Name != "" {
		b.WriteByte(' ')
		b.WriteString(Quote(e.Name))
	}
	if e.Detail != "" {
		b.WriteString(": ")
		b.WriteString(e.Detail)
	}
	if e.SQLState != "" {
		b.WriteString(" (SQLSTATE ")
		b.WriteString(e.SQLState)
		b.WriteByte(')')
	}
	return b.String()
}

// Unwrap returns the category and the cause.
func (e *Error) Unwrap() []error {
	out := make([]error, 0, 2)
	if e.Kind != nil {
		out = append(out, e.Kind)
	}
	if e.cause != nil {
		out = append(out, e.cause)
	}
	return out
}

// Fail returns an *Error of kind k.
func Fail(k error, clause, name, detail string) *Error {
	return &Error{Kind: k, Clause: clause, Name: name, Detail: detail}
}

// Wrap returns an *Error that keeps cause reachable through errors.Is and
// errors.As without showing it in Error().
func Wrap(k error, detail, state string, cause error) *Error {
	return &Error{Kind: k, Detail: detail, SQLState: state, cause: cause}
}

// Quote quotes a possibly untrusted name for an error message, truncated to a
// bounded length.
func Quote(s string) string {
	if len(s) > 64 {
		s = s[:64] + "..."
	}
	return strconv.Quote(s)
}
