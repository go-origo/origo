package tracing

import (
	"context"
	"errors"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/grpc/metadata"

	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/channel"
	"github.com/go-origo/origo/internal/observe"
)

// Start implements observe.Observer. Of op.Data it reads the trace context headers
// of a request and nothing else.
func (s *state) Start(ctx context.Context, op *observe.Op) context.Context {
	tracer := s.tracerFor(ctx)
	switch op.Kind {
	case observe.Request:
		s.serving()
		if r, ok := op.Data.(*http.Request); ok {
			ctx = s.incoming(ctx, r.Header.Values)
		}
		ctx, _ = tracer.Start(ctx, op.Name, trace.WithSpanKind(trace.SpanKindServer))
	case observe.Command:
		ctx = s.startCommand(ctx, tracer, op)
	case observe.Query:
		if !trace.SpanContextFromContext(ctx).IsValid() {
			return ctx
		}
		var span trace.Span
		ctx, span = tracer.Start(ctx, op.Name, trace.WithSpanKind(trace.SpanKindClient))
		if span.IsRecording() {
			describeQuery(span, op)
		}
	}
	return ctx
}

func (s *state) serving() {
	if !s.serves.Load() { // no write that every request shares
		s.serves.Store(true)
	}
}

func (s *state) startCommand(ctx context.Context, tracer trace.Tracer, op *observe.Op) context.Context {
	ch := text(op, "channel")
	if ch != "" && ch != "cli" {
		s.serving()
	}
	if ch == "grpc" {
		md, _ := metadata.FromIncomingContext(ctx)
		ctx = s.incoming(ctx, md.Get)
	}
	var opts []trace.SpanStartOption
	if ch != "" {
		opts = append(opts, trace.WithAttributes(attribute.String("origo.channel", ch)))
	}
	switch ch {
	case "ws", "queue", "cron":
		// Their context can come from a connection or a worker that lives for days.
		opts = append(opts, trace.WithNewRoot())
	}
	switch ch {
	case "grpc", "ws":
		opts = append(opts, trace.WithSpanKind(trace.SpanKindServer))
	case "queue":
		opts = append(opts, trace.WithSpanKind(trace.SpanKindConsumer))
	}
	ctx, _ = tracer.Start(ctx, op.Name, opts...)
	return ctx
}

// incoming returns ctx with the trace that the caller of a request sent, unless ctx
// already has a span.
func (s *state) incoming(ctx context.Context, header func(string) []string) context.Context {
	if s.cfg.IgnoreIncomingTraces || trace.SpanContextFromContext(ctx).IsValid() {
		return ctx
	}
	carrier := propagation.MapCarrier{}
	for _, name := range (propagation.TraceContext{}).Fields() {
		carrier[name] = strings.Join(header(name), ",")
	}
	return propagation.TraceContext{}.Extract(ctx, carrier)
}

// End implements observe.Observer.
func (s *state) End(ctx context.Context, op *observe.Op, _ time.Duration, err error) {
	span := trace.SpanFromContext(ctx)
	defer span.End()
	if !span.IsRecording() {
		return
	}
	switch op.Kind {
	case observe.Request:
		span.SetName(op.Name)
		span.SetAttributes(requestAttrs(op.Name)...)
		status, _ := strconv.Atoi(text(op, "status"))
		if status != 0 {
			span.SetAttributes(attribute.Int("http.response.status_code", status))
		}
		switch {
		case err != nil:
			class, description := errorClass(err)
			fail(span, class, description)
		case status >= 500:
			fail(span, strconv.Itoa(status), http.StatusText(status))
		}
	case observe.Command, observe.Query:
		if err != nil && (op.Kind == observe.Query || failed(err)) {
			class, description := errorClass(err)
			fail(span, class, description)
		}
	}
}

func fail(span trace.Span, class, description string) {
	span.SetAttributes(attribute.String("error.type", class))
	span.SetStatus(codes.Error, description)
}

// requestAttrs are the attributes that the name of a request holds, such as
// "GET /orders/{id}", "GET" without a route, or "HTTP" for an unknown method.
func requestAttrs(name string) []attribute.KeyValue {
	method, route, _ := strings.Cut(name, " ")
	if method == "HTTP" {
		method = "_OTHER"
	}
	attrs := []attribute.KeyValue{attribute.String("http.request.method", method)}
	if route != "" {
		attrs = append(attrs, attribute.String("http.route", route))
	}
	return attrs
}

func describeQuery(span trace.Span, op *observe.Op) {
	system := text(op, "dialect")
	if system == "postgres" {
		system = "postgresql"
	}
	attrs := []attribute.KeyValue{
		attribute.String("db.system.name", system),
		attribute.String("db.operation.name", op.Name),
	}
	if name := text(op, "connection"); name != "default" {
		attrs = append(attrs, attribute.String("origo.db.connection", name))
	}
	if sql, ok := sanitizeSQL(text(op, "sql")); ok {
		attrs = append(attrs, attribute.String("db.query.text", sql))
		if table := tableOf(op.Name, sql); table != "" {
			span.SetName(op.Name + " " + table)
			attrs = append(attrs, attribute.String("db.collection.name", table))
		}
	}
	span.SetAttributes(attrs...)
}

func text(op *observe.Op, key string) string {
	for _, a := range op.Attrs {
		if a.Key == key {
			return a.Value.String()
		}
	}
	return ""
}

var (
	internalExit    = core.ExitCode(core.Internal)
	unavailableExit = core.ExitCode(core.ChannelError(channel.Key{}, core.CategoryUnavailable, "", ""))
)

// failed reports whether err is internal or unavailable. The other categories are
// answers to the caller.
func failed(err error) bool {
	if e, ok := errors.AsType[*core.Error](err); ok && e != nil {
		return e.Base() == core.CategoryInternal || e.Base() == core.CategoryUnavailable
	}
	// A kind of the app can have an exit code of its own.
	if k, ok := errors.AsType[interface {
		error
		core.KindDef
	}](err); ok {
		return k.Kind().Base == core.CategoryUnavailable
	}
	code := core.ExitCode(err)
	return code == internalExit || code == unavailableExit
}

// errorClass returns the error.type and the description that a span exports for err.
// The message of an error type of a library can quote input, a URL or a value, so only
// a chain of plain texts is exported, as if the app wrote it: nothing tells the text of
// a library, or one copied with %v, from the app's own.
func errorClass(err error) (class, description string) {
	if e, ok := errors.AsType[interface {
		error
		SQLState() string
	}](err); ok {
		return databaseError(e.SQLState())
	}
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout", "timeout"
	case errors.Is(err, context.Canceled):
		return "canceled", "canceled"
	}
	e := foreign(err)
	if e == nil {
		return "_OTHER", err.Error()
	}
	typ := reflect.TypeOf(e).String()
	if typ == "*plan.Error" { // db.Error, whose package would add a database to the app
		if state := reflect.ValueOf(e).Elem().FieldByName("SQLState").String(); state != "" {
			return databaseError(state)
		}
		typ = "*db.Error"
	}
	return typ, typ
}

func databaseError(state string) (class, description string) {
	return state, "database error " + state
}

// foreign returns the first error of err's chain that is not a plain text of package
// errors or fmt, or nil.
func foreign(err error) error {
	switch reflect.TypeOf(err).String() {
	case "*errors.errorString", "*fmt.wrapError", "*fmt.wrapErrors", "*errors.joinError":
	default:
		return err
	}
	switch e := err.(type) {
	case interface{ Unwrap() error }:
		if cause := e.Unwrap(); cause != nil {
			return foreign(cause)
		}
	case interface{ Unwrap() []error }:
		for _, cause := range e.Unwrap() {
			if e := foreign(cause); e != nil {
				return e
			}
		}
	}
	return nil
}
