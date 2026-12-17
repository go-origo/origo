package db

import "github.com/go-origo/origo/database/internal/plan"

// Error categories, matched with errors.Is. ErrNotFound also matches
// sql.ErrNoRows. Errors carry context in an *Error, whose Error() never
// contains bound values or driver messages; the driver error stays reachable
// with errors.As. None of them maps to an HTTP or MCP response by itself:
// commands declare the failures their clients may see.
var (
	ErrNotConfigured     = plan.ErrNotConfigured
	ErrUnknownConnection = plan.ErrUnknownConnection
	ErrClosed            = plan.ErrClosed
	ErrInvalidModel      = plan.ErrInvalidModel
	ErrUnknownColumn     = plan.ErrUnknownColumn
	ErrUnknownRelation   = plan.ErrUnknownRelation
	ErrInvalidIdentifier = plan.ErrInvalidIdentifier
	ErrInvalidPredicate  = plan.ErrInvalidPredicate
	ErrInvalidQuery      = plan.ErrInvalidQuery
	ErrMissingWhere      = plan.ErrMissingWhere
	ErrNotFound          = plan.ErrNotFound
	ErrMultipleRows      = plan.ErrMultipleRows
	ErrUnsupported       = plan.ErrUnsupported
	ErrTransactionEnded  = plan.ErrTransactionEnded
	ErrConflict          = plan.ErrConflict
)

// Error is a database error with its category, model, clause and name.
type Error = plan.Error
