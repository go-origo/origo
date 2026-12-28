// Package sentry sends the unexpected errors of an origo app to Sentry, or to a server that
// speaks its protocol, such as GlitchTip or Bugsink.
//
// Importing the package and setting SENTRY_DSN is all the setup:
//
//	import _ "github.com/go-origo/origo/sentry"
//
//	# .env: empty locally, errors stay in the log
//	SENTRY_DSN=https://key@o1.ingest.sentry.io/2
//
// It sends what origo.Config.Errors.Report gets: undeclared errors and panics of commands on
// every channel, the error that ends a job, what the app passes to origo.Report, and the
// failures around commands that origo.Errors lists. An error that origo.Config.Errors.Ignore
// drops is not sent. Neither are those of scheduled jobs in an app that sets
// cron.Config.OnError, which takes them over: pass them to origo.Report there. A job that
// queue retries is sent when it is given up, and with QUEUE_REPORT_FIRST_FAILURE=true at its
// first failure too.
//
// # What an event holds
//
// An event has the message of the error, the types of the errors it wraps, the stack of a
// panic or of the call of origo.Report, and the tags command, channel, request_id and, in a
// queued job, job. The SDK adds the host name, the Go version and the modules of the program.
// It never has the input, the body, headers, cookies, the query, the IP address or the
// user.
//
// The messages of the wrapped errors stay out, since origo hides them on purpose: the one of
// a failed statement may quote a value of the user. The message of the error itself is sent
// as it is, so keep such values out of it, also of what fmt.Errorf wraps, or change it in
// Config.BeforeSend, whose hint has the original error.
//
// Events of the same command whose innermost errors have the same type are one issue, and so
// must be the code of an error that has one, such as an errno or a SQLSTATE. The
// errors of errors.New and fmt.Errorf, and panics, have no type that tells them apart, so
// the server groups those by stack and message as it does by default. Set
// Event.Fingerprint in Config.BeforeSend to group in another way.
//
// # Delivery
//
// Events are sent in the background, so a server that is slow or down neither delays nor
// fails a request: events are dropped when too many wait. When the app closes, it waits at
// most 2 seconds for those that are left.
package sentry

import (
	"cmp"
	"context"
	"errors"
	"log/slog"
	"math"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	sentrygo "github.com/getsentry/sentry-go"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/channel"
)

// Config is the sentry module configuration. Each field but BeforeSend has an environment
// variable, shown in its comment. Override it in bootstrap with
// origo.Section[sentry.Config](cfg).
type Config struct {
	// DSN is the address of the project, with its public key (SENTRY_DSN). Without it,
	// nothing is sent.
	DSN string
	// Environment is the environment of the events (SENTRY_ENVIRONMENT, default APP_ENV).
	Environment string
	// Release is the version of the app (SENTRY_RELEASE, default name@version from
	// APP_NAME and APP_VERSION, when there is a version).
	Release string
	// SampleRate is the share of the errors to send, above 0 and at most 1
	// (SENTRY_SAMPLE_RATE, default 1).
	SampleRate float64
	// BeforeSend changes an event before it is sent, or drops it by returning nil. The hint
	// has the original error. It runs before the client gets its response.
	BeforeSend func(*sentrygo.Event, *sentrygo.EventHint) *sentrygo.Event
}

// flushTimeout limits how long closing the app waits for events.
const flushTimeout = 2 * time.Second

var _ = origo.Register(origo.Module[Config, *reporter]{
	Name:    "sentry",
	Default: Config{SampleRate: 1},
	Env: func(c *Config, env *origo.Env) {
		c.DSN = env.String("DSN", c.DSN)
		c.Environment = env.String("ENVIRONMENT", c.Environment)
		c.Release = env.String("RELEASE", c.Release)
		if s := env.String("SAMPLE_RATE", ""); s != "" {
			rate, err := strconv.ParseFloat(s, 64)
			if err != nil {
				rate = math.NaN() // which validate rejects
			}
			c.SampleRate = rate
		}
		// sentry-cli reads these in the same .env file.
		for _, name := range []string{"AUTH_TOKEN", "ORG", "PROJECT"} {
			env.Lookup(name)
		}
	},
	Validate: validate,
	Start:    start,
	Stop:     func(ctx context.Context, r *reporter) error { return r.stop(ctx) },
	Report: func(r *reporter) func(context.Context, error) {
		if r.client == nil {
			return nil
		}
		return r.report
	},
	Deploy: func(c Config) []string {
		if c.DSN == "" {
			return []string{"SENTRY_DSN is not set: errors are only in the log"}
		}
		return nil
	},
	Describe: func(r *reporter) string { return cmp.Or(r.host, "off") },
})

func validate(c Config) error {
	var errs []error
	if c.DSN != "" {
		if _, err := sentrygo.NewDsn(c.DSN); err != nil {
			errs = append(errs, errors.New("SENTRY_DSN is not the DSN of a project, such as https://key@host/1")) // err quotes it
		}
	}
	if inRange := c.SampleRate > 0 && c.SampleRate <= 1; !inRange {
		errs = append(errs, errors.New("SENTRY_SAMPLE_RATE must be a number above 0 and at most 1; to send nothing, leave SENTRY_DSN empty"))
	}
	return errors.Join(errs...)
}

// reporter is the state of the module. client is nil without a DSN.
type reporter struct {
	client *sentrygo.Client
	host   string
	cfg    Config
}

// noRelease keeps the SDK from running git to find a release. No event has it.
const noRelease = "none"

func start(c Config) (*reporter, error) {
	r := &reporter{cfg: c}
	if c.DSN == "" {
		return r, nil
	}
	dsn, err := sentrygo.NewDsn(c.DSN)
	if err != nil {
		return nil, errors.New("SENTRY_DSN is not valid")
	}
	r.host = dsn.GetHost()
	// The app's own client: the global hub stays free for the app.
	r.client, err = sentrygo.NewClient(sentrygo.ClientOptions{
		Dsn: c.DSN, Release: noRelease, SampleRate: c.SampleRate, BeforeSend: c.BeforeSend,
	})
	if err != nil {
		return nil, errors.New("the Sentry client did not start")
	}
	r.client.AddEventProcessor(func(e *sentrygo.Event, _ *sentrygo.EventHint) *sentrygo.Event {
		if e.Release == noRelease {
			e.Release = ""
		}
		return e
	})
	return r, nil
}

func (r *reporter) stop(ctx context.Context) error {
	if r.client == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, flushTimeout)
	defer cancel()
	if r.client.FlushWithContext(ctx) {
		r.client.Close()
		return nil
	}
	slog.WarnContext(ctx, "sentry: the server did not take every error in time")
	go r.client.Close() // waits longer for a server that is down
	return nil
}

// report queues an event for err.
func (r *reporter) report(ctx context.Context, err error) {
	event := r.client.EventFromException(err, sentrygo.LevelError)
	trimStack(event, err)
	for i := range len(event.Exception) - 1 { // the last one is err itself
		event.Exception[i].Value = ""
	}
	app, _ := origo.AppOf(ctx)
	event.Environment = cmp.Or(r.cfg.Environment, app.Env)
	event.Release = r.cfg.Release
	if event.Release == "" && app.Version != "" {
		event.Release = strings.TrimPrefix(app.Name+"@"+app.Version, "@")
	}
	event.Tags = map[string]string{}
	if run := core.Current(ctx); run.Command != nil {
		event.Tags["command"] = run.Command.String()
		if kind := innermostKind(err); kind != "" {
			event.Fingerprint = []string{kind, run.Command.String()}
		}
	}
	if run := core.Outermost(channel.Key{}, ctx); run.Command != nil {
		event.Tags["channel"] = run.Channel
		if run.Channel == "queue" {
			event.Tags["job"] = run.Command.Address("queue")
		}
	}
	if id := channel.RequestID(ctx); id != "" {
		event.Tags["request_id"] = id
	}
	r.client.CaptureEvent(event, &sentrygo.EventHint{OriginalException: err, Context: ctx}, nil)
}

// trimStack corrects the stack the SDK gives to an error without one, that of its caller.
// It shows where the app called origo.Report. For an error that a command returned, it has
// only frames of origo, and is left out.
func trimStack(event *sentrygo.Event, err error) {
	if len(event.Exception) == 0 || sentrygo.ExtractStacktrace(err) != nil {
		return
	}
	last := &event.Exception[len(event.Exception)-1]
	if last.Stacktrace == nil {
		return
	}
	frames := last.Stacktrace.Frames // the outermost first
	at := slices.IndexFunc(frames, func(f sentrygo.Frame) bool {
		return f.Module == "github.com/go-origo/origo" && f.Function == "Report"
	})
	if at < 0 {
		last.Stacktrace = nil
		return
	}
	last.Stacktrace.Frames = frames[:at]
}

// innermostKind returns the type of the error that err wraps last, the first one of
// joined errors, with its code if it has one, or "" for a type that unrelated errors share.
func innermostKind(err error) string {
	for {
		var next error
		switch e := err.(type) {
		case interface{ Unwrap() error }:
			next = e.Unwrap()
		case interface{ Unwrap() []error }:
			if errs := e.Unwrap(); len(errs) > 0 {
				next = errs[0]
			}
		}
		if next == nil {
			t := reflect.TypeOf(err)
			pkg := t.PkgPath()
			if t.Kind() == reflect.Pointer {
				pkg = t.Elem().PkgPath()
			}
			if pkg == "errors" || pkg == "fmt" || pkg == "runtime" || t == reflect.TypeFor[*core.PanicError]() {
				return ""
			}
			return strings.TrimSpace(t.String() + " " + code(err))
		}
		err = next
	}
}

// code returns what tells apart the errors of a type that stands for many: the number of an
// errno, the SQLSTATE of PostgreSQL or the result code of SQLite.
func code(err error) string {
	switch e := err.(type) {
	case syscall.Errno:
		return strconv.FormatUint(uint64(e), 10)
	case interface{ SQLState() string }:
		return e.SQLState()
	case interface{ Code() int }:
		return strconv.Itoa(e.Code())
	}
	return ""
}
