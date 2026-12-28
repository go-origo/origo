package tracing

import (
	"cmp"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"
	"time"

	"go.opentelemetry.io/otel/trace"

	"github.com/go-origo/origo"
)

// Values of Config.Exporter.
const (
	OTLP    = "otlp"
	Console = "console"
	None    = "none"
)

// Config configures the traces of an app, from the OTEL_* variables. Change it in
// Configure with origo.Section[tracing.Config](cfg).
type Config struct {
	// Provider replaces the exporter that the other fields describe, for example
	// with one of a tracing vendor's module. When it has a Shutdown method, the app
	// calls it as it stops.
	Provider trace.TracerProvider
	// Exporter is OTLP (the default), Console or None (OTEL_TRACES_EXPORTER).
	// OTEL_SDK_DISABLED=true makes it None.
	Exporter string
	// Endpoint is the full URL OTLP sends traces to. Without one, nothing is
	// recorded. It is OTEL_EXPORTER_OTLP_TRACES_ENDPOINT, or
	// OTEL_EXPORTER_OTLP_ENDPOINT with /v1/traces added.
	Endpoint string
	// Headers are sent with each export, such as an API key
	// (OTEL_EXPORTER_OTLP_HEADERS, then OTEL_EXPORTER_OTLP_TRACES_HEADERS).
	Headers map[string]string
	// ServiceName is the name the traces are grouped under (OTEL_SERVICE_NAME). When
	// empty, it is service.name of ResourceAttributes, or else the app's name.
	ServiceName string
	// ResourceAttributes describe the service, such as
	// deployment.environment.name=production (OTEL_RESOURCE_ATTRIBUTES).
	ResourceAttributes map[string]string
	// Sampler decides which traces are kept (OTEL_TRACES_SAMPLER): always_on,
	// always_off, traceidratio, or one of them after parentbased_, which follows the
	// decision of the caller when a request continues a trace. The default is
	// parentbased_always_on.
	Sampler string
	// SamplerRatio is the part of the traces the traceidratio samplers keep, from 0
	// to 1 (OTEL_TRACES_SAMPLER_ARG).
	SamplerRatio float64
	// IgnoreIncomingTraces starts a new trace for each request, whatever its
	// traceparent header says (OTEL_IGNORE_INCOMING_TRACES). Set it for a service that
	// is open to the internet, where a client could otherwise choose trace IDs, hide
	// its requests from the traces or have more of them kept than Sampler does. When
	// only services you trust reach the app, OTEL_IGNORE_INCOMING_TRACES=false says so
	// to deploy:check.
	IgnoreIncomingTraces bool
	// ShutdownTimeout is how long the app waits as it stops for the last spans to be
	// exported (OTEL_SHUTDOWN_TIMEOUT). Zero means 5 seconds, and 1 second after a CLI
	// command.
	ShutdownTimeout time.Duration

	envErrs []error
	grpc    bool // the environment asks for OTLP over gRPC
	decided bool // the environment says whether to ignore incoming traces
}

// ignored are the other standard variables, without OTEL_. OpenTelemetry reads those
// that concern traces from the process environment. They are looked up so that a .env
// file shared with other tools does not fail the start.
var ignored = strings.Fields(`
	LOG_LEVEL PROPAGATORS CONFIG_FILE EXPERIMENTAL_CONFIG_FILE
	BSP_SCHEDULE_DELAY BSP_EXPORT_TIMEOUT BSP_MAX_QUEUE_SIZE BSP_MAX_EXPORT_BATCH_SIZE
	BLRP_SCHEDULE_DELAY BLRP_EXPORT_TIMEOUT BLRP_MAX_QUEUE_SIZE BLRP_MAX_EXPORT_BATCH_SIZE
	ATTRIBUTE_VALUE_LENGTH_LIMIT ATTRIBUTE_COUNT_LIMIT
	SPAN_ATTRIBUTE_VALUE_LENGTH_LIMIT SPAN_ATTRIBUTE_VALUE_DEPTH_LIMIT SPAN_ATTRIBUTE_COUNT_LIMIT
	SPAN_EVENT_COUNT_LIMIT SPAN_LINK_COUNT_LIMIT EVENT_ATTRIBUTE_COUNT_LIMIT LINK_ATTRIBUTE_COUNT_LIMIT
	LOGRECORD_ATTRIBUTE_VALUE_LENGTH_LIMIT LOGRECORD_ATTRIBUTE_COUNT_LIMIT
	METRICS_EXPORTER LOGS_EXPORTER EXPORTER_PROMETHEUS_HOST EXPORTER_PROMETHEUS_PORT
	METRICS_EXEMPLAR_FILTER METRIC_EXPORT_INTERVAL METRIC_EXPORT_TIMEOUT METRIC_EXPORT_MAX_BATCH_SIZE
	EXPORTER_OTLP_METRICS_ENDPOINT EXPORTER_OTLP_METRICS_HEADERS
	EXPORTER_OTLP_METRICS_TEMPORALITY_PREFERENCE EXPORTER_OTLP_METRICS_DEFAULT_HISTOGRAM_AGGREGATION
	EXPORTER_OTLP_LOGS_ENDPOINT EXPORTER_OTLP_LOGS_HEADERS
	EXPORTER_OTLP_SPAN_INSECURE EXPORTER_OTLP_METRIC_INSECURE`)

func init() {
	for _, signal := range []string{"", "TRACES_", "METRICS_", "LOGS_"} {
		for _, name := range []string{"PROTOCOL", "TIMEOUT", "COMPRESSION", "INSECURE", "CERTIFICATE", "CLIENT_KEY", "CLIENT_CERTIFICATE"} {
			ignored = append(ignored, "EXPORTER_OTLP_"+signal+name)
		}
	}
}

func readEnv(c *Config, env *origo.Env) {
	for _, name := range ignored {
		env.Lookup(name)
	}
	c.Exporter = strings.ToLower(env.String("TRACES_EXPORTER", c.Exporter))
	if env.Bool("SDK_DISABLED", false) {
		c.Exporter = None
	}
	if base := env.String("EXPORTER_OTLP_ENDPOINT", ""); base != "" {
		c.Endpoint = strings.TrimRight(base, "/") + "/v1/traces"
	}
	c.Endpoint = env.String("EXPORTER_OTLP_TRACES_ENDPOINT", c.Endpoint)
	c.grpc = strings.EqualFold(cmp.Or(env.String("EXPORTER_OTLP_TRACES_PROTOCOL", ""), env.String("EXPORTER_OTLP_PROTOCOL", "")), "grpc")
	c.pairs(&c.Headers, env, "EXPORTER_OTLP_HEADERS")
	c.pairs(&c.Headers, env, "EXPORTER_OTLP_TRACES_HEADERS")
	c.ServiceName = env.String("SERVICE_NAME", c.ServiceName)
	c.pairs(&c.ResourceAttributes, env, "RESOURCE_ATTRIBUTES")
	c.Sampler = strings.ToLower(env.String("TRACES_SAMPLER", c.Sampler))
	if v, ok := env.Lookup("IGNORE_INCOMING_TRACES"); ok && v != "" {
		c.IgnoreIncomingTraces, c.decided = env.Bool("IGNORE_INCOMING_TRACES", c.IgnoreIncomingTraces), true
	}
	c.ShutdownTimeout = env.Duration("SHUTDOWN_TIMEOUT", c.ShutdownTimeout)
	if arg := env.String("TRACES_SAMPLER_ARG", ""); arg != "" {
		ratio, err := strconv.ParseFloat(arg, 64)
		if err != nil {
			ratio = -1 // validate refuses it
		}
		c.SamplerRatio = ratio
	}
}

// pairs adds OpenTelemetry's list of percent-encoded pairs in the variable name to m.
func (c *Config) pairs(m *map[string]string, env *origo.Env, name string) {
	for _, pair := range env.List(name) {
		key, raw, ok := strings.Cut(pair, "=")
		value, err := url.PathUnescape(strings.TrimSpace(raw))
		if key = strings.TrimSpace(key); !ok || key == "" || err != nil {
			c.envErrs = append(c.envErrs, fmt.Errorf("OTEL_%s is not a list of key=value pairs with percent-encoded values", name))
			return
		}
		if *m == nil {
			*m = map[string]string{}
		}
		(*m)[key] = value
	}
}

// exports reports whether the app records traces.
func (c *Config) exports() bool {
	switch {
	case c.Provider != nil, c.Exporter == Console:
		return true
	case c.Exporter == None:
		return false
	}
	return c.Endpoint != ""
}

func validate(c Config) error {
	errs := c.envErrs
	switch c.Exporter {
	case "", OTLP, Console, None:
	default:
		errs = append(errs, errors.New("OTEL_TRACES_EXPORTER (Config.Exporter) must be otlp, console or none"))
	}
	if c.Endpoint != "" {
		u, err := url.Parse(c.Endpoint)
		switch {
		case err != nil || u.Host == "" || u.Scheme != "http" && u.Scheme != "https":
			errs = append(errs, errors.New("OTEL_EXPORTER_OTLP_ENDPOINT (Config.Endpoint) must be an http or https URL, such as http://localhost:4318"))
		case u.User != nil || u.RawQuery != "":
			errs = append(errs, errors.New("OTEL_EXPORTER_OTLP_ENDPOINT (Config.Endpoint) must have no user or query, which are not sent: put credentials in OTEL_EXPORTER_OTLP_HEADERS"))
		}
	}
	if samplers[strings.TrimPrefix(c.Sampler, "parentbased_")] == nil {
		errs = append(errs, errors.New("OTEL_TRACES_SAMPLER (Config.Sampler) must be always_on, always_off, traceidratio, parentbased_always_on, parentbased_always_off or parentbased_traceidratio"))
	}
	if !(c.SamplerRatio >= 0 && c.SamplerRatio <= 1) { // also refuses NaN
		errs = append(errs, errors.New("OTEL_TRACES_SAMPLER_ARG (Config.SamplerRatio) must be a number from 0 to 1"))
	}
	if c.ShutdownTimeout < 0 {
		errs = append(errs, errors.New("OTEL_SHUTDOWN_TIMEOUT (Config.ShutdownTimeout) must not be negative"))
	}
	return errors.Join(errs...)
}

func deploy(c Config) []string {
	if !c.exports() {
		return nil
	}
	var warnings []string
	if !c.IgnoreIncomingTraces && !c.decided {
		warnings = append(warnings, "a request continues the trace of its traceparent header, so any client can choose what is traced: set OTEL_IGNORE_INCOMING_TRACES=true, or false when only services you trust reach the app")
	}
	if c.Provider != nil {
		return warnings
	}
	if c.Exporter == Console {
		return append(warnings, "OTEL_TRACES_EXPORTER=console prints every trace to stderr: send them to a collector with otlp")
	}
	if u, err := url.Parse(c.Endpoint); err == nil && u.Scheme == "http" && len(c.Headers) > 0 && !loopback(u.Hostname()) {
		warnings = append(warnings, "OTEL_EXPORTER_OTLP_ENDPOINT is http, so the OTEL_EXPORTER_OTLP_HEADERS are sent without TLS")
	}
	if c.grpc {
		warnings = append(warnings, "OTEL_EXPORTER_OTLP_PROTOCOL=grpc has no effect, traces are sent over HTTP: set http/protobuf and the HTTP port of the collector, usually 4318")
	}
	return warnings
}

func loopback(host string) bool {
	return host == "localhost" || net.ParseIP(host).IsLoopback()
}
