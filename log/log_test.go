package log

import (
	"context"
	"encoding/json/v2"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/slogtest"
	"testing/synctest"
	"time"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/channel"
)

func dailyConfig(t *testing.T, format string) Config {
	t.Helper()
	return Config{Channels: []Channel{{Name: Daily, Format: format}}, Path: filepath.Join(t.TempDir(), "logs")}
}

func open(t *testing.T, cfg Config) *slog.Logger {
	t.Helper()
	if err := validate(cfg); err != nil {
		t.Fatal(err)
	}
	st, err := start(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := stop(context.Background(), st); err != nil {
			t.Error(err)
		}
	})
	return st.logger
}

// lines returns the lines of every file in dir, in the order of the days.
func lines(t *testing.T, dir string) []string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(dir, "origo-*.log"))
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, slices.Collect(strings.Lines(string(b)))...)
	}
	return out
}

func parseText(line string) map[string]any {
	out := map[string]any{}
	for line = strings.TrimSpace(line); line != ""; line = strings.TrimSpace(line) {
		key, rest, _ := strings.Cut(line, "=")
		value, after, _ := strings.Cut(rest, " ")
		if quoted, err := strconv.QuotedPrefix(rest); err == nil {
			value, _ = strconv.Unquote(quoted)
			after = rest[len(quoted):]
		}
		line = after
		in := out
		path := strings.Split(key, ".")
		for _, group := range path[:len(path)-1] {
			if in[group] == nil {
				in[group] = map[string]any{}
			}
			in = in[group].(map[string]any)
		}
		in[path[len(path)-1]] = value
	}
	return out
}

func parseJSON(t *testing.T, line string) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal([]byte(line), &out); err != nil {
		t.Fatalf("%v: %s", err, line)
	}
	return out
}

func TestHandlerContract(t *testing.T) {
	for _, format := range []string{Text, JSON} {
		t.Run(format, func(t *testing.T) {
			dirs := map[string]string{}
			slogtest.Run(t, func(t *testing.T) slog.Handler {
				cfg := dailyConfig(t, format)
				dirs[t.Name()] = cfg.Path
				return open(t, cfg).Handler()
			}, func(t *testing.T) map[string]any {
				got := lines(t, dirs[t.Name()])
				if len(got) != 1 {
					t.Fatalf("lines = %q", got)
				}
				if format == Text {
					return parseText(got[0])
				}
				m := parseJSON(t, got[0])
				m[slog.MessageKey] = m["message"] // the name slogtest looks for
				return m
			})
		})
	}
}

func TestJSONKeys(t *testing.T) {
	cfg := dailyConfig(t, JSON)
	l := open(t, cfg)
	ctx := With(channel.WithRequestID(t.Context(), "req-1"), "tenant", 7)
	l.WarnContext(ctx, "slow", "order", 42)
	got := parseJSON(t, lines(t, cfg.Path)[0])
	at, err := time.Parse(time.RFC3339Nano, got["time"].(string))
	if err != nil || at.Location() != time.UTC {
		t.Errorf("time = %v, want UTC", got["time"])
	}
	delete(got, "time")
	want := map[string]any{"level": "warning", "message": "slow", "order": 42.0, "tenant": 7.0, "request_id": "req-1"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("line = %v, want %v", got, want)
	}
}

// An attribute of ctx can't change what a parser reads as the level or message
// of a line. json.Unmarshal fails on a repeated name.
func TestContextNeverRepeatsALineKey(t *testing.T) {
	ctx := With(t.Context(), "level", "gold", "message", "theirs", "msg", "theirs", "time", "noon", "tenant", 7)
	cfg := dailyConfig(t, JSON)
	l := open(t, cfg)
	l.InfoContext(ctx, "placed")
	l.WithGroup("g").InfoContext(ctx, "placed", "level", "inner")
	for _, line := range lines(t, cfg.Path) {
		got := parseJSON(t, line)
		if got["level"] != "info" || got["message"] != "placed" || got["tenant"] != 7.0 || got["time"] == "noon" || got["msg"] != nil {
			t.Errorf("line = %s", line)
		}
	}
	if v, ok := Value(ctx, "level"); !ok || v.String() != "gold" {
		t.Errorf("Value = %v, %v", v, ok)
	}
}

// An attribute of the line or its logger can't hide the message, level or time
// either. It is written under another name.
func TestLineNeverRepeatsItsOwnKeys(t *testing.T) {
	reserved := []any{"time", "noon", "level", "gold", "msg", "m1", "message", "m2"}
	renamed := map[string]any{"attr.time": "noon", "attr.level": "gold", "attr.msg": "m1", "attr.message": "m2"}
	for name, tc := range map[string]struct {
		log  func(*slog.Logger)
		want map[string]any
	}{
		"line":         {func(l *slog.Logger) { l.Info("placed", append(reserved, "order", 42)...) }, renamed},
		"logger":       {func(l *slog.Logger) { l.With(reserved...).Info("placed", "order", 42) }, renamed},
		"inline group": {func(l *slog.Logger) { l.Info("placed", slog.Group("", reserved...), "order", 42) }, renamed},
		"inline value": {func(l *slog.Logger) { l.Info("placed", slog.Any("", inlined(reserved)), "order", 42) }, renamed},
		"named group":  {func(l *slog.Logger) { l.Info("placed", slog.Group("message", "id", 1.0), "order", 42) }, map[string]any{"attr.message": map[string]any{"id": 1.0}}},
		"in a group":   {func(l *slog.Logger) { l.With("order", 42).WithGroup("g").Info("placed", "message", "m2") }, map[string]any{"g": map[string]any{"message": "m2"}}},
	} {
		t.Run(name, func(t *testing.T) {
			cfg := dailyConfig(t, JSON)
			tc.log(open(t, cfg))
			got := parseJSON(t, lines(t, cfg.Path)[0]) // fails on a repeated name
			if got["time"] == "noon" || got["level"] != "info" || got["message"] != "placed" || got["order"] != 42.0 {
				t.Errorf("line = %v", got)
			}
			for _, key := range []string{"time", "level", "message", "order"} {
				delete(got, key)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("attributes = %v, want %v", got, tc.want)
			}
		})
	}
	cfg := dailyConfig(t, Text)
	open(t, cfg).Info("placed", reserved...)
	if got, want := lines(t, cfg.Path)[0], "level=INFO msg=placed attr.time=noon attr.level=gold attr.msg=m1 attr.message=m2\n"; !strings.HasSuffix(got, want) {
		t.Errorf("line = %q, want %q", got, want)
	}
}

type inlined []any

func (v inlined) LogValue() slog.Value { return slog.Group("", v...).Value }

// The attributes of ctx stay at the top level and never repeat a key.
func TestContextAttributes(t *testing.T) {
	ctx := With(channel.WithRequestID(t.Context(), "req-1"), "tenant", 7)
	for name, tc := range map[string]struct {
		log  func(*slog.Logger)
		want string
	}{
		"plain":          {func(l *slog.Logger) { l.InfoContext(ctx, "m", "a", 1) }, "a=1 tenant=7 request_id=req-1"},
		"no ctx":         {func(l *slog.Logger) { l.Info("m", "a", 1) }, "a=1"},
		"group":          {func(l *slog.Logger) { l.WithGroup("g").With("b", 2).InfoContext(ctx, "m", "tenant", 1) }, "tenant=7 request_id=req-1 g.b=2 g.tenant=1"},
		"before a group": {func(l *slog.Logger) { l.With("b", 2).WithGroup("g").InfoContext(ctx, "m", "a", 1) }, "b=2 tenant=7 request_id=req-1 g.a=1"},
		"line wins":      {func(l *slog.Logger) { l.InfoContext(ctx, "m", "tenant", 1) }, "tenant=1 request_id=req-1"},
		"logger wins":    {func(l *slog.Logger) { l.With("request_id", "x").InfoContext(ctx, "m") }, "request_id=x tenant=7"},
		"With wins":      {func(l *slog.Logger) { l.InfoContext(With(ctx, "request_id", "y"), "m") }, "tenant=7 request_id=y"},
		"replaced":       {func(l *slog.Logger) { l.InfoContext(With(ctx, "tenant", 8), "m") }, "tenant=8 request_id=req-1"},
		"inline, line":   {func(l *slog.Logger) { l.InfoContext(ctx, "m", slog.Group("", "tenant", 1)) }, "tenant=1 request_id=req-1"},
		"inline, logger": {func(l *slog.Logger) { l.With(slog.Any("", inlined{"tenant", 1})).InfoContext(ctx, "m") }, "tenant=1 request_id=req-1"},
		"inline, With": {func(l *slog.Logger) {
			l.InfoContext(With(With(ctx, slog.Group("", "a", 1, "tenant", 8)), slog.Group("", "b", 2)), "m", slog.Group("", "c", 3))
		}, "c=3 tenant=8 a=1 b=2 request_id=req-1"},
		"without, hidden": {func(l *slog.Logger) { l.InfoContext(WithHidden(Without(ctx, "tenant"), "admin", 1), "m") }, "request_id=req-1"},
	} {
		t.Run(name, func(t *testing.T) {
			cfg := dailyConfig(t, Text)
			tc.log(open(t, cfg))
			_, got, _ := strings.Cut(lines(t, cfg.Path)[0], "msg=m ")
			if strings.TrimSpace(got) != tc.want {
				t.Errorf("attributes = %q, want %q", got, tc.want)
			}
		})
	}
}

// Loggers made from one parent don't share what they add.
func TestSiblingLoggers(t *testing.T) {
	cfg := dailyConfig(t, Text)
	ctx := With(t.Context(), "tenant", 7)
	parent := open(t, cfg).With("x", 0).WithGroup("g").With("p", 1)
	a, b := parent.With("a", 1), parent.With("b", 2)
	a.InfoContext(ctx, "m")
	b.InfoContext(ctx, "m")
	for i, want := range []string{"x=0 tenant=7 g.p=1 g.a=1\n", "x=0 tenant=7 g.p=1 g.b=2\n"} {
		if got := lines(t, cfg.Path)[i]; !strings.HasSuffix(got, "msg=m "+want) {
			t.Errorf("line = %q, want %q", got, want)
		}
	}
}

func TestContextValues(t *testing.T) {
	ctx := With(t.Context(), slog.Int("a", 1), "b", "two")
	if v, ok := Value(ctx, "b"); !ok || v.String() != "two" {
		t.Errorf("Value = %v, %v", v, ok)
	}
	if got := Attrs(With(ctx)); len(got) != 2 {
		t.Errorf("Attrs after With without arguments = %v", got)
	}
	if _, ok := Value(ctx, "c"); ok {
		t.Error("Value found a missing key")
	}
	Attrs(ctx)[0] = slog.Int("changed", 1)
	child := Without(ctx, "a")
	if got := Attrs(ctx); len(got) != 2 || got[0].Key != "a" {
		t.Errorf("Attrs = %v: a caller or a child changed them", got)
	}
	if got := Attrs(child); len(got) != 1 || got[0].Key != "b" {
		t.Errorf("Attrs after Without = %v", got)
	}

	ctx = WithHidden(ctx, "admin", 7)
	if v, ok := Hidden[int](ctx, "admin"); !ok || v != 7 {
		t.Errorf("Hidden[int] = %v, %v", v, ok)
	}
	if v, ok := Hidden[int64](ctx, "admin"); !ok || v != 7 {
		t.Errorf("Hidden[int64] = %v, %v", v, ok)
	}
	if v, ok := Hidden[string](ctx, "admin"); ok || v != "" {
		t.Errorf("Hidden[string] = %q, %v", v, ok)
	}
	if v, ok := Hidden[int](WithHidden(ctx, "admin", 8), "admin"); !ok || v != 8 {
		t.Errorf("Hidden after a second WithHidden = %v, %v", v, ok)
	}
	if _, ok := Hidden[int](WithoutHidden(ctx, "admin"), "admin"); ok {
		t.Error("Hidden found a removed key")
	}
	if len(Attrs(ctx)) != 2 {
		t.Errorf("Attrs shows hidden values: %v", Attrs(ctx))
	}
}

func TestLevels(t *testing.T) {
	const own = "github.com/go-origo/origo/log"
	for level, want := range map[string]string{
		"info":                             "info error",
		"warning":                          "error",
		"debug":                            "debug info error",
		"error," + own + "=debug":          "debug info error",
		"error,origo/log=info":             "info error",
		"error,log=info":                   "info error",
		"error,go=debug,rigo/log=debug":    "error",
		"error,log=info,origo/log=warning": "error",
		"debug,log=error":                  "error",
		"origo/log=debug":                  "debug info error",
	} {
		t.Run(level, func(t *testing.T) {
			cfg := dailyConfig(t, Text)
			var err error
			if cfg.Level, cfg.Levels, err = parseLevels(level); err != nil {
				t.Fatal(err)
			}
			l := open(t, cfg)
			l.Debug("debug")
			// Closures and generic functions belong to the package they are in.
			func() { l.Info("info") }()
			logGeneric[os.File](l)
			var got []string
			for _, line := range lines(t, cfg.Path) {
				got = append(got, parseText(line)["msg"].(string))
			}
			if strings.Join(got, " ") != want {
				t.Errorf("logged %v, want %s", got, want)
			}
		})
	}
}

func logGeneric[T any](l *slog.Logger) { l.Error("error") }

func TestChannelLevel(t *testing.T) {
	cfg := dailyConfig(t, Text)
	cfg.Channels[0].Level = slog.LevelWarn
	l := open(t, cfg)
	l.Info("no")
	l.Warn("yes")
	if got := lines(t, cfg.Path); len(got) != 1 || !strings.Contains(got[0], "msg=yes") {
		t.Errorf("lines = %q", got)
	}
}

// An entry of LOG_LEVEL goes below the level of a channel, as in Laravel, but not
// below what the handler of a driver enables itself.
func TestPackageLevelAndTheLevelOfAChannel(t *testing.T) {
	var own strings.Builder
	cfg := dailyConfig(t, Text)
	cfg.Channels[0].Level = slog.LevelError
	cfg.Channels = append(cfg.Channels, Channel{Name: "alerts"})
	cfg.Drivers = []Driver{{Name: "alerts", Open: func(slog.Level) (slog.Handler, error) {
		return slog.NewTextHandler(&own, &slog.HandlerOptions{Level: slog.LevelError}), nil
	}}}
	cfg.Levels = map[string]slog.Level{"origo/log": slog.LevelDebug}
	l := open(t, cfg)
	l.Debug("debug")
	l.Error("error")
	if got := lines(t, cfg.Path); len(got) != 2 {
		t.Errorf("daily = %q, want both lines", got)
	}
	if got := own.String(); strings.Contains(got, "msg=debug") || !strings.Contains(got, "msg=error") {
		t.Errorf("alerts = %q, want only the error", got)
	}
}

// Two channels with their own levels share what is known of each place that logs.
func TestPackageLevelsOfTwoChannels(t *testing.T) {
	for name, tt := range map[string]struct {
		levels     map[string]slog.Level
		noPC       bool
		info, warn string
	}{
		"another package":  {levels: map[string]slog.Level{"web/middleware": slog.LevelDebug}, info: "INFO WARN", warn: "WARN"},
		"a lower level":    {levels: map[string]slog.Level{"origo/log": slog.LevelDebug}, info: "DEBUG INFO WARN", warn: "DEBUG INFO WARN"},
		"a higher level":   {levels: map[string]slog.Level{"origo/log": slog.LevelError}},
		"no known package": {levels: map[string]slog.Level{"origo/log": slog.LevelDebug}, noPC: true, info: "INFO WARN", warn: "WARN"},
	} {
		t.Run(name, func(t *testing.T) {
			var info, warn strings.Builder
			l := open(t, Config{
				Levels:   tt.levels,
				Channels: []Channel{{Name: "warn", Level: slog.LevelWarn}, {Name: "info"}},
				Drivers:  []Driver{textDriver("warn", &warn), textDriver("info", &info)},
			})
			// The second round finds the level of the line in the cache.
			for range 2 {
				info.Reset()
				warn.Reset()
				for _, level := range []slog.Level{slog.LevelDebug, slog.LevelInfo, slog.LevelWarn} {
					if !tt.noPC {
						l.Log(t.Context(), level, level.String())
					} else if err := l.Handler().Handle(t.Context(), slog.NewRecord(time.Now(), level, level.String(), 0)); err != nil {
						t.Fatal(err)
					}
				}
				if got := messages(info.String()); got != tt.info {
					t.Errorf("info got %q, want %q", got, tt.info)
				}
				if got := messages(warn.String()); got != tt.warn {
					t.Errorf("warn got %q, want %q", got, tt.warn)
				}
			}
		})
	}
}

func textDriver(name string, w io.Writer) Driver {
	return Driver{Name: name, Open: func(level slog.Level) (slog.Handler, error) {
		return slog.NewTextHandler(w, &slog.HandlerOptions{Level: level}), nil
	}}
}

// messages returns the message of each text line.
func messages(text string) string {
	var out []string
	for line := range strings.Lines(text) {
		out = append(out, parseText(line)["msg"].(string))
	}
	return strings.Join(out, " ")
}

// verbose enables debug only for the loggers derived from it.
type verbose struct {
	slog.Handler
	derived bool
}

func (h verbose) Enabled(_ context.Context, level slog.Level) bool {
	return h.derived || level >= slog.LevelInfo
}

func (h verbose) WithAttrs(attrs []slog.Attr) slog.Handler {
	return verbose{h.Handler.WithAttrs(attrs), true}
}

func (h verbose) WithGroup(name string) slog.Handler { return verbose{h.Handler.WithGroup(name), true} }

func TestDerivedHandlerOfADriverEnablesMore(t *testing.T) {
	var out strings.Builder
	l := open(t, Config{
		Levels:   map[string]slog.Level{"origo/log": slog.LevelDebug},
		Channels: []Channel{{Name: "verbose"}},
		Drivers: []Driver{{Name: "verbose", Open: func(level slog.Level) (slog.Handler, error) {
			return verbose{Handler: slog.NewTextHandler(&out, &slog.HandlerOptions{Level: level})}, nil
		}}},
	})
	l.Debug("root")
	l.WithGroup("g").Debug("group")
	l.With("k", 1).Debug("attrs")
	if got := messages(out.String()); got != "group attrs" {
		t.Errorf("logged %q, want the lines of the derived loggers", got)
	}
}

// Config.Handler gets the lines that the levels of the channels drop.
func TestHandlerGetsWhatPackageLevelsDrop(t *testing.T) {
	var own, all strings.Builder
	l := open(t, Config{
		Levels:   map[string]slog.Level{"web/middleware": slog.LevelDebug},
		Channels: []Channel{{Name: "own"}},
		Drivers:  []Driver{textDriver("own", &own)},
		Handler: func(next slog.Handler) slog.Handler {
			return slog.NewMultiHandler(next, slog.NewTextHandler(&all, &slog.HandlerOptions{Level: slog.LevelDebug}))
		},
	})
	l.DebugContext(With(t.Context(), "tenant", 7), "debug")
	if own.Len() != 0 || !strings.Contains(all.String(), "msg=debug tenant=7") {
		t.Errorf("channel got %q, Config.Handler got %q", own.String(), all.String())
	}
}

func TestPackageLevelsConcurrency(t *testing.T) {
	var out strings.Builder
	l := open(t, Config{
		Levels:   map[string]slog.Level{"web/middleware": slog.LevelDebug},
		Channels: []Channel{{Name: "out"}},
		Drivers:  []Driver{textDriver("out", &out)},
	})
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for range 50 {
				l.Debug("debug")
				l.Info("info")
				func() { l.Debug("debug") }()
			}
		})
	}
	wg.Wait()
	if got := out.String(); strings.Count(got, "msg=info") != 400 || strings.Contains(got, "msg=debug") {
		t.Errorf("logged %d lines, want the 400 of info", strings.Count(got, "\n"))
	}
}

func TestDailyRotation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := dailyConfig(t, Text)
		cfg.Days = 3
		if err := os.MkdirAll(cfg.Path, 0o700); err != nil {
			t.Fatal(err)
		}
		// None of these is a file of the channel.
		others := []string{"origo-1999-01-01.log.gz", "origo-1999-1-1.log", "origo-1999-13-01.log", "app-1999-01-01.log", "origo-.log", "notes.txt"}
		for _, name := range append(others, "origo-1999-01-01.log") {
			if err := os.WriteFile(filepath.Join(cfg.Path, name), nil, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.Mkdir(filepath.Join(cfg.Path, "origo-1999-01-02.log"), 0o700); err != nil {
			t.Fatal(err)
		}
		l := open(t, cfg)
		start := time.Now()
		var days []string
		for i := range 5 {
			y, m, d := start.AddDate(0, 0, i).Date()
			time.Sleep(time.Until(time.Date(y, m, d, 23, 59, 59, 0, time.Local)))
			days = append(days, time.Now().Format(time.DateOnly))
			l.Info("late", "day", i)
		}
		var got []string
		entries, err := os.ReadDir(cfg.Path)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range entries {
			got = append(got, e.Name())
		}
		want := append(others, "origo-1999-01-02.log")
		for _, day := range days[2:] {
			want = append(want, "origo-"+day+".log")
		}
		slices.Sort(want)
		if !slices.Equal(got, want) {
			t.Fatalf("files = %q\nwant    %q", got, want)
		}
		b, err := os.ReadFile(filepath.Join(cfg.Path, "origo-"+days[4]+".log"))
		if err != nil || strings.Count(string(b), "\n") != 1 || !strings.Contains(string(b), "day=4") {
			t.Errorf("last file = %q, %v", b, err)
		}
	})
}

// No line is lost or cut when many goroutines write over midnight.
func TestDailyConcurrency(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := dailyConfig(t, JSON)
		cfg.Days = 2
		l := open(t, cfg)
		y, m, d := time.Now().Date()
		time.Sleep(time.Until(time.Date(y, m, d+1, 0, 0, 0, 0, time.Local)) - 10*time.Millisecond)
		var wg sync.WaitGroup
		for g := range 20 {
			wg.Go(func() {
				for i := range 20 {
					l.Info("m", "g", g, "i", i)
					time.Sleep(time.Millisecond)
				}
			})
		}
		wg.Wait()
		got := lines(t, cfg.Path)
		seen := map[[2]any]bool{}
		for _, line := range got {
			m := parseJSON(t, line)
			seen[[2]any{m["g"], m["i"]}] = true
		}
		files, _ := filepath.Glob(filepath.Join(cfg.Path, "*"))
		if len(got) != 400 || len(seen) != 400 || len(files) != 2 {
			t.Errorf("%d lines, %d different, %d files", len(got), len(seen), len(files))
		}
	})
}

func TestDailyFailsStartup(t *testing.T) {
	cfg := dailyConfig(t, Text)
	if err := os.WriteFile(cfg.Path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := start(cfg); err == nil || !strings.Contains(err.Error(), "the channel daily") {
		t.Errorf("start = %v", err)
	}
}

func TestDailyReopensAfterClose(t *testing.T) {
	cfg := dailyConfig(t, Text)
	st, err := start(cfg)
	if err != nil {
		t.Fatal(err)
	}
	st.logger.Info("one")
	for range 2 {
		if err := st.close(); err != nil {
			t.Fatal(err)
		}
	}
	st.logger.Info("two")
	if err := st.close(); err != nil {
		t.Fatal(err)
	}
	if got := lines(t, cfg.Path); len(got) != 2 {
		t.Errorf("lines = %q", got)
	}
}

func TestEnv(t *testing.T) {
	read := func(vars map[string]string) Config {
		c := Config{Channels: []Channel{{Name: Stderr}}, Format: Text, Days: 14, Path: "storage/logs"}
		readEnv(&c, origo.NewEnv(vars).WithPrefix("LOG_"))
		return c
	}
	if got, want := read(nil), (Config{Channels: []Channel{{Name: Stderr}}, Format: Text, Days: 14, Path: "storage/logs"}); !reflect.DeepEqual(got, want) {
		t.Errorf("defaults = %+v", got)
	}
	got := read(map[string]string{
		"LOG_CHANNEL": "stderr, Daily,my-vendor", "LOG_LEVEL": "warning, shop/billing = debug", "LOG_FORMAT": "JSON",
		"LOG_DAILY_LEVEL": "error", "LOG_DAILY_FORMAT": "text", "LOG_MY_VENDOR_LEVEL": "critical",
		"LOG_DAILY_DAYS": "0", "LOG_DAILY_PATH": "/var/log/shop", "LOG_INCOMING_REQUEST_ID": "true",
	})
	want := Config{
		Channels: []Channel{{Name: Stderr}, {Name: Daily, Level: slog.LevelError, Format: Text}, {Name: "my-vendor", Level: slog.LevelError}},
		Level:    slog.LevelWarn, Levels: map[string]slog.Level{"shop/billing": slog.LevelDebug},
		Format: JSON, Path: "/var/log/shop", IncomingRequestID: true,
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("config = %+v\nwant     %+v", got, want)
	}

	drivers := []Driver{{Name: "vendor", Open: func(slog.Level) (slog.Handler, error) { return slog.DiscardHandler, nil }}}
	for _, tc := range []struct {
		vars map[string]string
		want string
	}{
		{map[string]string{"LOG_LEVEL": "loud"}, "LOG_LEVEL: use debug"},
		{map[string]string{"LOG_LEVEL": "info,debug"}, "LOG_LEVEL: only one"},
		{map[string]string{"LOG_LEVEL": "info,=debug"}, "LOG_LEVEL: each package"},
		{map[string]string{"LOG_LEVEL": "a=info,a=debug"}, "LOG_LEVEL: each package"},
		{map[string]string{"LOG_LEVEL": "a=x"}, "LOG_LEVEL: use debug"},
		{map[string]string{"LOG_DAILY_LEVEL": "a=info"}, "LOG_DAILY_LEVEL: use debug"},
		{map[string]string{"LOG_FORMAT": "xml"}, "must be text or json"},
		{map[string]string{"LOG_CHANNEL": "slack"}, "available: stderr, stdout, daily, vendor"},
		{map[string]string{"LOG_CHANNEL": "stderr,stderr"}, "lists stderr twice"},
		{map[string]string{"LOG_DAILY_DAYS": "-1"}, "must not be negative"},
		{map[string]string{"LOG_CHANNEL": "vendor", "LOG_VENDOR_LEVEL": "debug"}, ""},
	} {
		cfg := read(tc.vars)
		cfg.Drivers = drivers
		err := validate(cfg)
		if tc.want == "" && err != nil || tc.want != "" && (err == nil || strings.Count(err.Error(), tc.want) != 1) {
			t.Errorf("%v: %v, want %q once", tc.vars, err, tc.want)
		}
	}
	for name, d := range map[string]Driver{
		"two channels named daily": {Name: Daily, Open: drivers[0].Open},
		"lower case":               {Name: "Vendor", Open: drivers[0].Open},
		"has no Open":              {Name: "vendor"},
	} {
		if err := validate(Config{Channels: []Channel{{Name: Stderr}}, Drivers: []Driver{d}}); err == nil || !strings.Contains(err.Error(), name) {
			t.Errorf("%+v: %v", d, err)
		}
	}
	if err := validate(Config{}); err == nil {
		t.Error("validate accepted no channels")
	}
}

// The variables of a channel may stay in .env while LOG_CHANNEL leaves it out.
func TestUnusedChannelInDotEnv(t *testing.T) {
	file := filepath.Join(t.TempDir(), ".env")
	if err := os.WriteFile(file, []byte("LOG_CHANNEL=stderr\nLOG_DAILY_LEVEL=warning\nLOG_STDOUT_FORMAT=json\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := origo.New(origo.Options[core.App]{Env: origo.ReadEnvFile(file)}); err != nil {
		t.Error(err)
	}
}

type closing struct {
	slog.Handler
	closed *[]string
}

func (c closing) Close() error {
	*c.closed = append(*c.closed, "driver")
	return errors.New("close failed")
}

func TestDriversAndHandler(t *testing.T) {
	var driver, vendor strings.Builder
	var closed []string
	var opened slog.Level
	app, err := origo.New(origo.Options[core.App]{
		Env: origo.NewEnv(map[string]string{"LOG_CHANNEL": "vendor", "LOG_VENDOR_LEVEL": "warning", "LOG_LEVEL": "info,elsewhere=debug"}),
		Configure: func(cfg *origo.Config, _ *origo.Env) {
			c := origo.Section[Config](cfg)
			c.Drivers = []Driver{{Name: "vendor", Open: func(level slog.Level) (slog.Handler, error) {
				opened = level
				return closing{slog.NewTextHandler(&driver, &slog.HandlerOptions{Level: level}), &closed}, nil
			}}}
			c.Handler = func(next slog.Handler) slog.Handler {
				return slog.NewMultiHandler(next, slog.NewTextHandler(&vendor, nil))
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	st, err := module.Of(app)
	if err != nil {
		t.Fatal(err)
	}
	ctx := With(t.Context(), "tenant", 7)
	st.logger.InfoContext(ctx, "info")
	st.logger.WarnContext(ctx, "warning")
	if opened != slog.LevelDebug {
		t.Errorf("Open got the level %s, want the lowest one", opened)
	}
	if got := driver.String(); strings.Contains(got, "msg=info") || !strings.Contains(got, "msg=warning tenant=7") {
		t.Errorf("driver got %q", got)
	}
	if got := vendor.String(); !strings.Contains(got, "msg=info tenant=7") || !strings.Contains(got, "msg=warning tenant=7") {
		t.Errorf("Config.Handler got %q", got)
	}
	if err := app.Close(t.Context()); err == nil || !strings.Contains(err.Error(), "close failed") || len(closed) != 1 {
		t.Errorf("Close = %v, closed %v", err, closed)
	}
}

type hanging struct{ slog.Handler }

func (hanging) Close() error { select {} }

func TestStopKeepsTheDeadline(t *testing.T) {
	st := &state{closers: []io.Closer{hanging{}}}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Millisecond)
	defer cancel()
	if err := stop(ctx, st); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("stop = %v", err)
	}
}

func TestStartFailureClosesTheOthers(t *testing.T) {
	var closed []string
	_, err := start(Config{
		Channels: []Channel{{Name: "one"}, {Name: "two"}},
		Drivers: []Driver{
			{Name: "one", Open: func(slog.Level) (slog.Handler, error) { return closing{slog.DiscardHandler, &closed}, nil }},
			{Name: "two", Open: func(slog.Level) (slog.Handler, error) { return nil, errors.New("no DSN") }},
		},
	})
	if err == nil || !strings.Contains(err.Error(), "the channel two: no DSN") || len(closed) != 1 {
		t.Errorf("start = %v, closed %v", err, closed)
	}
}

func FuzzParseLevels(f *testing.F) {
	for _, s := range []string{"info", "info,app/orders=debug", ",", "a=b=c", "=", "info , x = error "} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		_, packages, err := parseLevels(s)
		if err != nil && packages != nil {
			t.Errorf("%q: packages with an error", s)
		}
		if _, ok := packages[""]; ok {
			t.Errorf("%q: an entry without a package", s)
		}
	})
}

func BenchmarkDisabledLevel(b *testing.B) {
	st, err := start(Config{
		Channels: []Channel{{Name: "discard"}},
		Drivers:  []Driver{{Name: "discard", Open: func(slog.Level) (slog.Handler, error) { return slog.NewTextHandler(io.Discard, nil), nil }}},
	})
	if err != nil {
		b.Fatal(err)
	}
	ctx := With(b.Context(), "tenant", 7)
	b.Run("disabled", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			st.logger.DebugContext(ctx, "query", "rows", 3)
		}
	})
	b.Run("enabled", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			st.logger.InfoContext(ctx, "query", "rows", 3)
		}
	})
}

func BenchmarkPackageLevels(b *testing.B) {
	logger := func(b *testing.B, channels ...Channel) *slog.Logger {
		st, err := start(Config{
			Levels:   map[string]slog.Level{"web/middleware": slog.LevelDebug},
			Channels: channels,
			Drivers:  []Driver{textDriver("one", io.Discard), textDriver("two", io.Discard)},
		})
		if err != nil {
			b.Fatal(err)
		}
		return st.logger
	}
	one, two := Channel{Name: "one"}, Channel{Name: "two", Level: slog.LevelWarn}
	ctx := With(channel.WithRequestID(b.Context(), "req-1"), "tenant", 7)
	b.Run("DroppedDebug/1ch", func(b *testing.B) {
		l := logger(b, one)
		b.ReportAllocs()
		for b.Loop() {
			l.DebugContext(ctx, "query", "rows", 3)
		}
	})
	b.Run("DroppedDebug/2ch", func(b *testing.B) {
		l := logger(b, one, two)
		b.ReportAllocs()
		for b.Loop() {
			l.DebugContext(ctx, "query", "rows", 3)
		}
	})
	b.Run("EnabledInfo", func(b *testing.B) {
		l := logger(b, one)
		b.ReportAllocs()
		for b.Loop() {
			l.InfoContext(ctx, "query", "rows", 3)
		}
	})
	// A new logger that meets 1000 places that log.
	b.Run("Cold1000", func(b *testing.B) {
		first := reflect.ValueOf(start).Pointer() + 1
		b.ReportAllocs()
		for b.Loop() {
			h := logger(b, one).Handler()
			for pc := range uintptr(1000) {
				if err := h.Handle(ctx, slog.NewRecord(time.Time{}, slog.LevelDebug, "query", first+pc)); err != nil {
					b.Fatal(err)
				}
			}
		}
	})
}
