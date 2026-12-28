package log

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"runtime/debug"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/web/middleware"
)

// requests gives each HTTP request an ID and logs a line when it ends.
func requests(st *state) func(http.Handler) http.Handler {
	var opts []middleware.RequestIDOption
	if st.incomingRequestID {
		opts = append(opts, middleware.WithIncomingRequestIDHeader("X-Request-Id"))
	}
	withID := middleware.RequestID(opts...)
	return func(next http.Handler) http.Handler {
		return withID(middleware.Logger(slog.New(requestLine{}))(panics(next)))
	}
}

// panics logs a panic with the ID of its request, which the "http: panic serving"
// line of net/http does not have, and lets it go on. A panic in a command never
// gets here: core logs it.
func panics(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		defer func() {
			p := recover()
			if p == nil {
				return
			}
			if err, ok := p.(error); !ok || !errors.Is(err, http.ErrAbortHandler) {
				slog.ErrorContext(ctx, "request panicked", "method", r.Method, "path", r.URL.Path,
					slog.Group("panic", "value", p, "stack", string(debug.Stack())))
			}
			panic(p)
		}()
		next.ServeHTTP(w, r)
	})
}

// requestLine passes the record of middleware.Logger to slog's default logger
// at the level and with the names of the request line.
type requestLine struct{}

// level is info only in the local environment: elsewhere the proxy in front of
// the app usually logs each request already.
func (requestLine) level(ctx context.Context) slog.Level {
	if app, err := origo.AppOf(ctx); err == nil && app.Env == "local" {
		return slog.LevelInfo
	}
	return slog.LevelDebug
}

func (h requestLine) Enabled(ctx context.Context, _ slog.Level) bool {
	return slog.Default().Enabled(ctx, h.level(ctx))
}

func (h requestLine) Handle(ctx context.Context, record slog.Record) error {
	got := make(map[string]slog.Value, record.NumAttrs())
	record.Attrs(func(a slog.Attr) bool {
		got[a.Key] = a.Value
		return true
	})
	method, path, status := got["method"].String(), got["path"].String(), got["status"].Int64()
	if status == 0 {
		status = http.StatusSwitchingProtocols // a hijacked connection, such as a WebSocket
	}
	line := slog.NewRecord(record.Time, h.level(ctx), fmt.Sprintf("%s %s %d", method, path, status), record.PC)
	line.AddAttrs(
		slog.String("method", method),
		slog.String("path", path),
		slog.Int64("status", status),
		slog.Float64("duration_ms", float64(got["duration"].Duration().Microseconds())/1000),
		slog.Int64("bytes", got["bytes"].Int64()),
	)
	return slog.Default().Handler().Handle(ctx, line)
}

// middleware.Logger calls neither of these.
func (h requestLine) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h requestLine) WithGroup(string) slog.Handler      { return h }
