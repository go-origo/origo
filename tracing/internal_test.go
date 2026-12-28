package tracing

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"
	"google.golang.org/grpc/metadata"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/observe"
)

type app struct{ core.Core[app] }

// configure returns the final configuration of an app whose .env file is dotenv.
func configure(t *testing.T, dotenv string) (Config, error) {
	t.Helper()
	path := filepath.Join(t.TempDir(), ".env")
	if err := os.WriteFile(path, []byte(dotenv), 0o600); err != nil {
		t.Fatal(err)
	}
	var c Config
	a, err := origo.New(origo.Options[app]{
		Env:       origo.ReadEnvFile(path),
		Configure: func(cfg *origo.Config, _ *origo.Env) { c = *origo.Section[Config](cfg) },
	})
	if err == nil {
		err = a.Close(t.Context())
	}
	return c, err
}

func TestConfig(t *testing.T) {
	for _, tt := range []struct {
		env     string
		exports bool
		about   string
	}{
		{"", false, "off"},
		{"OTEL_EXPORTER_OTLP_ENDPOINT=http://localhost:4318", true, "otlp to localhost:4318"},
		{"OTEL_TRACES_EXPORTER=otlp", false, "off"},
		{"OTEL_TRACES_EXPORTER=Console", true, "console"},
		{"OTEL_TRACES_EXPORTER=console\nOTEL_EXPORTER_OTLP_ENDPOINT=http://localhost:4318", true, "console"},
		{"OTEL_TRACES_EXPORTER=none\nOTEL_EXPORTER_OTLP_ENDPOINT=http://localhost:4318", false, "off"},
		{"OTEL_SDK_DISABLED=true\nOTEL_EXPORTER_OTLP_ENDPOINT=http://localhost:4318", false, "off"},
	} {
		c, err := configure(t, tt.env)
		if err != nil {
			t.Fatalf("%s: %v", tt.env, err)
		}
		s, err := start(c)
		if err != nil {
			t.Fatalf("%s: %v", tt.env, err)
		}
		if s.on != tt.exports || s.about != tt.about {
			t.Errorf("%s: on %t, about %q", tt.env, s.on, s.about)
		}
	}
}

func TestInvalidConfig(t *testing.T) {
	for env, want := range map[string]string{
		"OTEL_TRACES_EXPORTER=zipkin-secret":                            "otlp, console or none",
		"OTEL_EXPORTER_OTLP_ENDPOINT=secret:4318":                       "must be an http or https URL",
		"OTEL_EXPORTER_OTLP_TRACES_ENDPOINT=https://h/v1/traces?secret": "OTEL_EXPORTER_OTLP_HEADERS",
		"OTEL_EXPORTER_OTLP_ENDPOINT=https://user:secret@h":             "OTEL_EXPORTER_OTLP_HEADERS",
		"OTEL_EXPORTER_OTLP_HEADERS=secret":                             "OTEL_EXPORTER_OTLP_HEADERS is not a list",
		"OTEL_RESOURCE_ATTRIBUTES=a=%zzsecret":                          "OTEL_RESOURCE_ATTRIBUTES is not a list",
		"OTEL_TRACES_SAMPLER=secret":                                    "must be always_on",
		"OTEL_TRACES_SAMPLER_ARG=secret":                                "from 0 to 1",
		"OTEL_TRACES_SAMPLER_ARG=NaN":                                   "from 0 to 1",
		"OTEL_IGNORE_INCOMING_TRACES=perhaps":                           "OTEL_IGNORE_INCOMING_TRACES",
		"OTEL_SHUTDOWN_TIMEOUT=-1s":                                     "must not be negative",
		"OTEL_SERVICE_NAMES=shop":                                       "the otel module has no such variable",
	} {
		_, err := configure(t, env)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want %q", env, err, want)
		}
		if err != nil && strings.Contains(err.Error(), "secret") {
			t.Errorf("%s: the error quotes the value: %v", env, err)
		}
	}
}

func TestOtherStandardVariables(t *testing.T) {
	var env strings.Builder
	for _, name := range ignored {
		env.WriteString("OTEL_" + name + "=x\n")
	}
	for _, name := range []string{"OTEL_EXPORTER_OTLP_PROTOCOL", "OTEL_EXPORTER_OTLP_TRACES_TIMEOUT", "OTEL_BSP_MAX_QUEUE_SIZE", "OTEL_METRICS_EXPORTER"} {
		if !strings.Contains(env.String(), name+"=") {
			t.Errorf("%s is not accepted", name)
		}
	}
	if _, err := configure(t, env.String()); err != nil {
		t.Error(err)
	}
}

func TestDeploy(t *testing.T) {
	headers := map[string]string{"authorization": "secret"}
	for _, tt := range []struct {
		cfg  Config
		want string
	}{
		{Config{Exporter: Console}, "prints every trace"},
		{Config{Endpoint: "http://otlp.example.com/v1/traces", Headers: headers}, "without TLS"},
		{Config{Endpoint: "http://collector:4318/v1/traces"}, ""},
		{Config{Endpoint: "http://127.0.0.1:4318/v1/traces", Headers: headers}, ""},
		{Config{Endpoint: "https://otlp.example.com/v1/traces", Headers: headers}, ""},
		{Config{}, ""},
	} {
		tt.cfg.IgnoreIncomingTraces = true
		got := strings.Join(deploy(tt.cfg), "\n")
		if tt.want == "" && got != "" || !strings.Contains(got, tt.want) || strings.Contains(got, "secret") {
			t.Errorf("%+v: %q, want %q", tt.cfg, got, tt.want)
		}
	}
}

func TestIgnoreIncomingTraces(t *testing.T) {
	const export = "OTEL_EXPORTER_OTLP_ENDPOINT=http://localhost:4318\n"
	for env, want := range map[string]struct{ ignores, warns bool }{
		"":                                      {false, false}, // nothing is recorded
		export:                                  {false, true},
		"OTEL_TRACES_EXPORTER=console":          {false, true},
		export + "OTEL_IGNORE_INCOMING_TRACES=": {false, true},
		export + "OTEL_IGNORE_INCOMING_TRACES=true":  {true, false},
		export + "OTEL_IGNORE_INCOMING_TRACES=false": {false, false},
	} {
		c, err := configure(t, env)
		if err != nil {
			t.Fatalf("%s: %v", env, err)
		}
		warns := strings.Contains(strings.Join(deploy(c), "\n"), "set OTEL_IGNORE_INCOMING_TRACES=true")
		if c.IgnoreIncomingTraces != want.ignores || warns != want.warns {
			t.Errorf("%s: ignores %t, warns %t", env, c.IgnoreIncomingTraces, warns)
		}
	}
	if got := deploy(Config{Provider: noop.NewTracerProvider()}); len(got) != 1 {
		t.Errorf("an own provider: %q", got)
	}
}

// stopping is a provider that keeps how long its Shutdown may take.
type stopping struct {
	trace.TracerProvider
	left time.Duration
}

func (p *stopping) Shutdown(ctx context.Context) error {
	deadline, _ := ctx.Deadline()
	p.left = time.Until(deadline)
	return nil
}

// Only an app that serves waits long for a collector: a script runs many commands.
func TestShutdownTimeout(t *testing.T) {
	for name, tt := range map[string]struct {
		timeout time.Duration
		op      *observe.Op
		want    time.Duration
	}{
		"cli":        {0, command("hello", "cli"), time.Second},
		"queue":      {0, command("send", "queue"), 5 * time.Second},
		"request":    {0, &observe.Op{Kind: observe.Request, Name: "GET /"}, 5 * time.Second},
		"configured": {3 * time.Second, command("hello", "cli"), 3 * time.Second},
	} {
		p := &stopping{TracerProvider: noop.NewTracerProvider()}
		s, err := start(Config{Provider: p, ShutdownTimeout: tt.timeout})
		if err != nil {
			t.Fatal(err)
		}
		s.Start(t.Context(), tt.op)
		s.stop(t.Context())
		if p.left > tt.want || p.left < tt.want-500*time.Millisecond {
			t.Errorf("%s: waits %v, want %v", name, p.left, tt.want)
		}
	}
}

func TestDeployGRPC(t *testing.T) {
	for env, warns := range map[string]bool{
		"OTEL_EXPORTER_OTLP_PROTOCOL=grpc":                                                   true,
		"OTEL_EXPORTER_OTLP_TRACES_PROTOCOL=grpc":                                            true,
		"OTEL_EXPORTER_OTLP_PROTOCOL=grpc\nOTEL_EXPORTER_OTLP_TRACES_PROTOCOL=http/protobuf": false,
		"OTEL_EXPORTER_OTLP_PROTOCOL=http/protobuf":                                          false,
	} {
		c, err := configure(t, "OTEL_EXPORTER_OTLP_ENDPOINT=http://collector:4317\n"+env)
		if err != nil {
			t.Fatalf("%s: %v", env, err)
		}
		if got := strings.Contains(strings.Join(deploy(c), "\n"), "sent over HTTP"); got != warns {
			t.Errorf("%s: warns %t", env, got)
		}
	}
}

// recording returns a state that records in memory.
func recording(t *testing.T) (*state, *tracetest.SpanRecorder) {
	rec := tracetest.NewSpanRecorder()
	s, err := start(Config{Provider: sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec))})
	if err != nil {
		t.Fatal(err)
	}
	return s, rec
}

func command(name, ch string) *observe.Op {
	return &observe.Op{Kind: observe.Command, Name: name, Attrs: []slog.Attr{slog.String("channel", ch)}}
}

func TestGRPCContinuesTrace(t *testing.T) {
	s, rec := recording(t)
	const id = "4bf92f3577b34da6a3ce929d0e0e4736"
	ctx := metadata.NewIncomingContext(t.Context(), metadata.Pairs("traceparent", "00-"+id+"-00f067aa0ba902b7-01"))
	for ch, want := range map[string]bool{"grpc": true, "cli": false} {
		op := command("orders.Place", ch)
		s.End(s.Start(ctx, op), op, 0, nil)
		span := rec.Ended()[len(rec.Ended())-1]
		if got := span.SpanContext().TraceID().String() == id; got != want {
			t.Errorf("%s continues the trace: %t", ch, got)
		}
	}
}

func TestLongLivedChannelsStartTraces(t *testing.T) {
	s, _ := recording(t)
	outer := s.Start(t.Context(), &observe.Op{Kind: observe.Request, Name: "GET /ws"})
	for ch, own := range map[string]bool{"ws": true, "queue": true, "cron": true, "http": false, "mcp": false, "": false} {
		inner := s.Start(outer, command("orders.Place", ch))
		same := trace.SpanContextFromContext(inner).TraceID() == trace.SpanContextFromContext(outer).TraceID()
		if same == own {
			t.Errorf("%q: a trace of its own is %t", ch, !same)
		}
	}
}

func TestStatementOutsideSpan(t *testing.T) {
	s, rec := recording(t)
	op := &observe.Op{Kind: observe.Query, Name: "SELECT", Attrs: []slog.Attr{slog.String("sql", "SELECT 1")}}
	s.End(s.Start(t.Context(), op), op, 0, nil)
	if n := len(rec.Started()); n != 0 {
		t.Errorf("%d spans, want none", n)
	}
}

func TestConsole(t *testing.T) {
	var out bytes.Buffer
	printer := newConsole(&out)
	s, err := start(Config{Provider: sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(printer))})
	if err != nil {
		t.Fatal(err)
	}
	request := &observe.Op{Kind: observe.Request, Name: "POST /orders"}
	ctx := s.Start(t.Context(), request)
	place := command("orders.Place", "http")
	inner := s.Start(ctx, place)
	insert := &observe.Op{Kind: observe.Query, Name: "INSERT", Attrs: []slog.Attr{slog.String("sql", "INSERT INTO orders VALUES ($1)")}}
	s.End(s.Start(inner, insert), insert, 0, nil)
	_, span := s.tracer.Start(inner, "charge\n\x1b[2Jcard\u202e")
	span.SetStatus(codes.Error, "\x1b]0;declined\adeclined")
	span.End()
	s.End(inner, place, 0, nil)
	if out.Len() != 0 {
		t.Errorf("printed before the trace ended: %s", &out)
	}
	request.Attrs = []slog.Attr{slog.Int("status", 201)}
	s.End(ctx, request, 0, nil)

	const want = `POST /orders 201   0.0ms
  orders.Place     0.0ms
    INSERT orders  0.0ms
    charge card    0.0ms  failed: declined
`
	got := regexp.MustCompile(`\d+\.\dms`).ReplaceAllString(out.String(), "0.0ms")
	if got != want {
		t.Errorf("printed:\n%s\nwant:\n%s", got, want)
	}
	if n := len(printer.nodes); n != 0 {
		t.Errorf("%d spans are kept in memory", n)
	}
}

func TestConsoleForgottenEnd(t *testing.T) {
	var out bytes.Buffer
	printer := newConsole(&out)
	provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(printer))
	tracer := provider.Tracer("test")
	printed := func(want string) {
		t.Helper()
		got := regexp.MustCompile(`\d+\.\dms`).ReplaceAllString(out.String(), "0.0ms")
		if got != want {
			t.Errorf("printed:\n%s\nwant:\n%s", got, want)
		}
		out.Reset()
	}

	ctx, root := tracer.Start(t.Context(), "root")
	open, late := tracer.Start(ctx, "late")
	_, child := tracer.Start(open, "child")
	child.End()
	root.End()
	printed("root           0.0ms\n  late     not ended\n    child      0.0ms\n")
	if n := len(printer.nodes); n != 0 {
		t.Errorf("%d spans are kept in memory", n)
	}
	late.End()
	printed("late  0.0ms\n")

	ctx, _ = tracer.Start(t.Context(), "root")
	_, child = tracer.Start(ctx, "child")
	child.End()
	printed("")
	if err := provider.Shutdown(t.Context()); err != nil {
		t.Fatal(err)
	}
	printed("root     not ended\n  child      0.0ms\n")
}

func TestErrorKinds(t *testing.T) {
	for _, tt := range []struct {
		err  error
		want bool
	}{
		{core.Internal, true},
		{core.ValidationErrors(core.FieldError{Field: "x", Message: "is required"}), false},
		{noCredit{}, false},
		{gatewayDown{}, true},
		{context.DeadlineExceeded, true},
	} {
		if got := failed(tt.err); got != tt.want {
			t.Errorf("%T failed: %t", tt.err, got)
		}
	}
}

type noCredit struct{ core.ErrOf[noCredit] }

func (noCredit) Kind() core.ErrKind {
	return core.ErrKind{Name: "payment_required", Base: core.CategoryForbidden, Exit: 20}
}

type gatewayDown struct{ core.ErrOf[gatewayDown] }

func (gatewayDown) Kind() core.ErrKind {
	return core.ErrKind{Name: "gateway_down", Base: core.CategoryUnavailable, Exit: 21}
}
