// Package logtest records the log lines of an app under test:
//
//	o, logs := logtest.Isolate(bootstrap.Options())
//	c := origotest.New(t, o)
//	c.HTTP("POST /orders", origotest.JSON(in)).OK()
//	logtest.AssertLogged(t, logs, slog.LevelInfo, "order placed", "order", 42)
package logtest

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/log"
	"github.com/go-origo/origo/log/internal/testhook"
)

// Record is a logged line.
type Record struct {
	Level   slog.Level
	Message string
	// Attrs holds the attributes of the line, of its logger and of its ctx, such
	// as command and what log.With added. One in a group has the key "group.key".
	Attrs []slog.Attr
}

// String shows r as the text format does, without the time.
func (r Record) String() string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s %q", r.Level, r.Message)
	for _, a := range r.Attrs {
		fmt.Fprintf(&b, " %s=%s", a.Key, a.Value)
	}
	return b.String()
}

// Fake records the lines of one app. It is safe for concurrent use.
type Fake struct {
	mu      sync.Mutex
	records []Record
}

// Records returns the lines logged so far.
func (f *Fake) Records() []Record {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.records)
}

// Isolate returns o with a log that only records, at every level whatever
// LOG_LEVEL says: it writes to no channel, and Config.Handler does not run.
//
// Its first call makes slog's default logger one that finds the app of a line in
// its ctx, so tests can run in parallel. A line logged without the ctx of the
// app, such as with slog.Info, goes to standard error and is not recorded.
func Isolate[S any](o origo.Options[S]) (origo.Options[S], *Fake) {
	install()
	f := &Fake{}
	configure := o.Configure
	o.Configure = func(cfg *origo.Config, env *origo.Env) {
		if configure != nil {
			configure(cfg, env)
		}
		c := origo.Section[log.Config](cfg)
		c.Channels = []log.Channel{{Name: "logtest"}}
		c.Drivers = []log.Driver{{Name: "logtest", Open: func(slog.Level) (slog.Handler, error) { return recorder{fake: f}, nil }}}
		c.Level, c.Levels, c.Handler = slog.LevelDebug, nil, nil
	}
	return o, f
}

// AssertLogged fails the test unless a line has the level, the message and every
// given attribute: alternating keys and values, or slog.Attr values. Values are
// compared as text, so 42 equals an int64 or an ID type of the app with that value.
func AssertLogged(t testing.TB, f *Fake, level slog.Level, message string, attrs ...any) {
	t.Helper()
	if want := wanted(level, message, attrs); !f.has(want) {
		t.Fatalf("no such line was logged: %s\n%s", want, f)
	}
}

// AssertNotLogged fails the test when a line has the level, the message and every
// given attribute.
func AssertNotLogged(t testing.TB, f *Fake, level slog.Level, message string, attrs ...any) {
	t.Helper()
	if want := wanted(level, message, attrs); f.has(want) {
		t.Fatalf("unexpected line: %s\n%s", want, f)
	}
}

func wanted(level slog.Level, message string, attrs []any) Record {
	return Record{level, message, flatten(nil, "", slog.Group("", attrs...))}
}

func (f *Fake) has(want Record) bool {
	return slices.ContainsFunc(f.Records(), func(r Record) bool {
		if r.Level != want.Level || r.Message != want.Message {
			return false
		}
		for _, w := range want.Attrs {
			if !slices.ContainsFunc(r.Attrs, func(a slog.Attr) bool {
				return a.Key == w.Key && a.Value.String() == w.Value.String()
			}) {
				return false
			}
		}
		return true
	})
}

// String lists the recorded lines.
func (f *Fake) String() string {
	records := f.Records()
	if len(records) == 0 {
		return "nothing was logged with a ctx of the app"
	}
	var b strings.Builder
	b.WriteString("logged:")
	for _, r := range records {
		b.WriteString("\n  " + r.String())
	}
	return b.String()
}

// recorder is the handler of a Fake.
type recorder struct {
	fake  *Fake
	group string // "" or "a.b."
	attrs []slog.Attr
}

func (recorder) Enabled(context.Context, slog.Level) bool { return true }

func (r recorder) Handle(_ context.Context, record slog.Record) error {
	line := Record{record.Level, record.Message, slices.Clone(r.attrs)}
	record.Attrs(func(a slog.Attr) bool {
		line.Attrs = flatten(line.Attrs, r.group, a)
		return true
	})
	r.fake.mu.Lock()
	defer r.fake.mu.Unlock()
	r.fake.records = append(r.fake.records, line)
	return nil
}

func (r recorder) WithAttrs(attrs []slog.Attr) slog.Handler {
	r.attrs = slices.Clone(r.attrs)
	for _, a := range attrs {
		r.attrs = flatten(r.attrs, r.group, a)
	}
	return r
}

func (r recorder) WithGroup(name string) slog.Handler {
	if name != "" {
		r.group += name + "."
	}
	return r
}

// flatten appends a to attrs, or what is in it when it is a group.
func flatten(attrs []slog.Attr, group string, a slog.Attr) []slog.Attr {
	a.Value = a.Value.Resolve()
	if a.Value.Kind() != slog.KindGroup {
		if a.Equal(slog.Attr{}) {
			return attrs
		}
		return append(attrs, slog.Attr{Key: group + a.Key, Value: a.Value})
	}
	if a.Key != "" {
		group += a.Key + "."
	}
	for _, member := range a.Value.Group() {
		attrs = flatten(attrs, group, member)
	}
	return attrs
}

// install makes the router slog's default. Its fallback never uses the logger it
// replaces: slog and log would wait for each other.
var install = sync.OnceFunc(func() {
	slog.SetDefault(slog.New(router{fallback: slog.NewTextHandler(os.Stderr, nil)}))
})

// router passes each record to the log of the app its ctx belongs to.
type router struct {
	fallback slog.Handler
	// with repeats WithAttrs and WithGroup on the handler of the app.
	with []func(slog.Handler) slog.Handler
}

func (r router) handler(ctx context.Context) slog.Handler {
	h := testhook.Handler(ctx)
	if h == nil {
		return r.fallback
	}
	for _, apply := range r.with {
		h = apply(h)
	}
	return h
}

func (r router) Enabled(ctx context.Context, level slog.Level) bool {
	return r.handler(ctx).Enabled(ctx, level)
}

func (r router) Handle(ctx context.Context, record slog.Record) error {
	return r.handler(ctx).Handle(ctx, record)
}

func (r router) WithAttrs(attrs []slog.Attr) slog.Handler {
	return r.and(func(h slog.Handler) slog.Handler { return h.WithAttrs(attrs) })
}

func (r router) WithGroup(name string) slog.Handler {
	return r.and(func(h slog.Handler) slog.Handler { return h.WithGroup(name) })
}

func (r router) and(apply func(slog.Handler) slog.Handler) router {
	r.fallback = apply(r.fallback)
	r.with = append(slices.Clip(r.with), apply)
	return r
}
