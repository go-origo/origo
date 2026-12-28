package plan

import (
	"cmp"
	"context"
	"log/slog"
	"strings"
	"time"

	"github.com/go-origo/origo/internal/observe"
)

// ExecutedQuery is db.ExecutedQuery.
type ExecutedQuery struct {
	// SQL is the statement with its placeholders, never the bound values.
	// Literals written into raw SQL are part of it.
	SQL string
	// Duration is the time until the statement completed or failed, or until its rows
	// closed for one that returns rows.
	Duration time.Duration
	// Dialect is the SQL dialect of the connection.
	Dialect Dialect
	// Connection is "default" or a name of Config.Connections.
	Connection string
	// ErrorClass is "" for a statement that completed, else what kind of error it had,
	// such as "SQLSTATE 23505" or "deadline exceeded", never its message.
	ErrorClass string
}

// Reporter reports the statements of one connection: to the observers of the
// app, to the debug log and to the listener.
type Reporter struct {
	Dialect    Dialect
	Connection string
	// Listener may be nil.
	Listener func(ctx context.Context, q ExecutedQuery)
	// Class names what kind of error err is, for ErrorClass.
	Class func(err error) string
	// Log writes the debug line. Package db sets it, so that the line comes from
	// that package for loggers with a level for each package.
	Log func(ctx context.Context, q ExecutedQuery)
}

// Statement is a statement that started. End of the zero value does nothing.
type Statement struct {
	r           *Reporter
	ctx         context.Context // the observers'
	sql         string
	start       time.Time
	end         func(error, ...slog.Attr)
	log, listen bool
}

// listening marks the context a listener gets.
type listening struct{}

// Start reports that query starts. The statement must run with the context it
// returns, and End must be called when it is over. Without observers, a listener
// and the debug level it allocates nothing.
func (r *Reporter) Start(ctx context.Context, query string) (context.Context, Statement) {
	log := slog.Default().Enabled(ctx, slog.LevelDebug)
	listen := r.Listener != nil && ctx.Value(listening{}) == nil
	observed := observe.From(ctx) != nil
	if !log && !listen && !observed {
		return ctx, Statement{}
	}
	s := Statement{r: r, ctx: ctx, sql: query, start: time.Now(), log: log, listen: listen}
	if observed {
		s.ctx, s.end = observe.Start(ctx, observe.Op{Kind: observe.Query, Name: cmp.Or(keyword(query), r.Dialect.String()), Attrs: []slog.Attr{
			slog.String("sql", query),
			slog.String("dialect", r.Dialect.String()),
			slog.String("connection", r.Connection),
		}})
	}
	return s.ctx, s
}

// End reports the statement, whose error is err. ctx is the one Start got.
// Release the session first, so that the listener can run a query of its own.
func (s Statement) End(ctx context.Context, err error) {
	if s.r == nil {
		return
	}
	q := ExecutedQuery{SQL: s.sql, Duration: time.Since(s.start), Dialect: s.r.Dialect, Connection: s.r.Connection}
	if s.end != nil {
		s.end(err)
	}
	if err != nil && (s.log || s.listen) {
		q.ErrorClass = s.r.Class(err)
	}
	if s.log {
		s.r.Log(s.ctx, q) //nolint:contextcheck // derived from ctx by the observers
	}
	if s.listen {
		s.r.Listener(context.WithValue(ctx, listening{}, true), q)
	}
}

// keyword returns the first word of query in upper case, such as "SELECT", or "".
func keyword(query string) string {
	query = strings.TrimLeft(query, " \t\r\n(")
	end := strings.IndexFunc(query, func(r rune) bool { return (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') })
	if end >= 0 {
		query = query[:end]
	}
	return strings.ToUpper(query)
}
