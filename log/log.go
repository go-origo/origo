// Package log gives every line of log/slog a level, a format and the request or
// command it belongs to.
//
// Importing the package is the setup. [origo.Run] then makes the logger of the
// app slog's default, so that what the app, origo and other libraries log
// through it goes to the same channels. [origo.New] never changes the default:
//
//	import _ "github.com/go-origo/origo/log"
//
// The app keeps using log/slog, with the functions that take a ctx. A line
// logged without one, such as with slog.Info, is not tagged:
//
//	ctx = log.With(ctx, "tenant", tenant.ID)
//	slog.InfoContext(ctx, "order placed", "order", order.ID)
//	// time=... level=INFO msg="order placed" order=42 tenant=7 command=orders.Place channel=http request_id=...
//
// Call slog.Default and slog.With where the app logs, never earlier: a logger
// kept from before Run set the default, in a package variable, Configure or the
// Start of a module, still belongs to the log package. Its lines, errors too,
// arrive here with the level info and their attributes as part of the message,
// and LOG_LEVEL=warning drops them.
//
// # Environment
//
//	LOG_CHANNEL=stderr             a comma-separated list: stderr, stdout, daily or a driver
//	LOG_LEVEL=info                 debug, info, warning or error, and package=level entries
//	LOG_FORMAT=text                text or json
//	LOG_<CHANNEL>_LEVEL            the level of one channel, such as LOG_DAILY_LEVEL
//	LOG_<CHANNEL>_FORMAT           the format of one channel, such as LOG_STDERR_FORMAT
//	LOG_DAILY_PATH=storage/logs    the directory of the daily files
//	LOG_DAILY_DAYS=14              the days of files to keep, 0 for all of them
//	LOG_INCOMING_REQUEST_ID=true   keep the X-Request-Id that a request arrives with
//
// An entry of LOG_LEVEL names a package by its import path or its last segments,
// and does not cover the packages below it:
//
//	LOG_LEVEL=info,github.com/acme/shop/billing=debug,acme/mailer=error
//
// Such an entry also replaces the level of each channel: with it,
// LOG_DAILY_LEVEL=error still writes the debug lines of billing. A channel that
// must never get them, such as one that sends alerts, is a [Driver] whose handler
// has its own level: one whose Enabled returns false for debug gets no debug line.
//
// A JSON line has the keys time (in UTC), level (in lower case) and message, and
// each attribute at the top level next to them. In both formats, an attribute of
// the line named time, level, msg or message is written as attr.time, attr.level,
// attr.msg or attr.message, so that it can't hide what the line says.
//
// # Channels
//
// The stdout channel writes to standard error when the program runs with
// arguments: a CLI command prints its result on standard output, and "<app> mcp"
// speaks its protocol there.
//
// The daily channel writes one file per day, such as origo-2026-12-28.log, at
// midnight in the local time zone, and removes only files with such a name.
//
// # Requests
//
// Each HTTP request has an ID, which its lines carry as request_id and the
// response as X-Request-Id. A request that arrives with that header keeps its
// ID when it is at most 128 printable ASCII characters without spaces, so that one
// ID follows it from a proxy through every service. Without a proxy that sets the
// header, a client can choose the ID and use it for many requests: set
// LOG_INCOMING_REQUEST_ID=false, and each request gets a new one.
//
// A line follows each request, with the method, path (never the query), status,
// duration_ms and bytes. It has the level info when APP_ENV is local and debug
// elsewhere, where a proxy usually logs requests; LOG_LEVEL=info,web/middleware=debug
// turns it on. A panic outside a command, such as in a middleware, is an error line
// "request panicked" with the ID, value and stack; when nothing was sent yet, the
// line of its request has the status 500. The panic then goes on to net/http, which
// closes the connection and logs it without the ID.
//
// This happens around web.Config.Middleware, so the lines and responses of the
// app's own middleware are covered; only what web.Config.CrossOrigin rejects is
// not. The app needs neither RequestID nor Logger of web/middleware.
//
// Tests capture lines with origo/log/logtest.
package log

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"slices"
	"strings"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/internal/drivers"
	"github.com/go-origo/origo/log/internal/testhook"
)

// The formats of LOG_FORMAT.
const (
	Text = "text"
	JSON = "json"
)

// The built-in channels of LOG_CHANNEL.
const (
	Stderr = "stderr"
	Stdout = "stdout"
	Daily  = "daily"
)

var builtin = []string{Stderr, Stdout, Daily}

// Channel is one destination of the log.
type Channel struct {
	// Name is Stderr, Stdout, Daily or the name of one of Config.Drivers.
	Name string
	// Level is the lowest level the channel writes (LOG_<NAME>_LEVEL), read once
	// at startup. Nil uses Config.Level.
	Level slog.Leveler
	// Format is Text or JSON (LOG_<NAME>_FORMAT). Empty uses Config.Format. A
	// driver has its own format.
	Format string
}

// Driver adds a channel, such as one that sends lines to a log service:
//
//	origo.Section[log.Config](cfg).Drivers = []log.Driver{{Name: "vendor", Open: openVendor}}
//	// LOG_CHANNEL=stderr,vendor
type Driver struct {
	// Name is the name of the channel in LOG_CHANNEL: lower case letters, digits,
	// - and _. An app that takes the name out of LOG_CHANNEL also takes
	// LOG_<NAME>_LEVEL out of its .env file, where a variable that no channel
	// reads fails startup.
	Name string
	// Open returns the handler of the channel, which gets only records that
	// reach level or the level of their package, and that it enables. It must not
	// log. A handler that is an io.Closer is closed when the app stops, after the
	// other modules. Run gives all modules together 30 seconds and does not wait
	// longer for Close.
	Open func(level slog.Level) (slog.Handler, error)
}

// RegisterDriver adds d to the Config.Drivers of every app of the program, and returns d. A
// driver package calls it, so that importing the package is enough:
//
//	var Driver = log.RegisterDriver(log.Driver{...})
func RegisterDriver(d Driver) Driver {
	return drivers.Register(d, func(c *Config) *[]Driver { return &c.Drivers })
}

// Config is the configuration of the log. Override it in bootstrap with
// origo.Section[log.Config](cfg).
type Config struct {
	// Channels receive every line that reaches their level (LOG_CHANNEL).
	Channels []Channel
	// Level is the lowest level written (LOG_LEVEL).
	Level slog.Level
	// Levels replaces the level of every channel, also one with its own, for the
	// lines of a package, by its import path or its last segments (the
	// package=level entries of LOG_LEVEL).
	Levels map[string]slog.Level
	// Format is Text (the default) or JSON (LOG_FORMAT).
	Format string
	// Days is how many days of files the daily channel keeps, today included
	// (LOG_DAILY_DAYS). 0 keeps all of them.
	Days int
	// Path is the directory of the daily channel (LOG_DAILY_PATH).
	Path string
	// IncomingRequestID keeps the X-Request-Id that a request arrives with
	// (LOG_INCOMING_REQUEST_ID). It is true by default. Set it to false when no
	// proxy in front of the app sets that header, since a client can then choose it.
	IncomingRequestID bool
	// Drivers are channels besides the built-in ones, for LOG_CHANNEL to name. Importing the
	// package of one adds it. Append one of the app's own, which replaces an imported one with
	// its name.
	Drivers []Driver
	// Handler wraps the handler of all the channels, for example to send lines
	// somewhere else as well. Its lines have the attributes of ctx. LOG_LEVEL
	// filters only next:
	//
	//	func(next slog.Handler) slog.Handler { return slog.NewMultiHandler(next, vendor) }
	Handler func(next slog.Handler) slog.Handler

	// invalid holds what is wrong with the environment, for validate.
	invalid []error
}

var module = origo.Register(origo.Module[Config, *state]{
	Name: "log",
	Default: Config{
		Channels: []Channel{{Name: Stderr}},
		Level:    slog.LevelInfo,
		Format:   Text,
		Days:     14,
		Path:     "storage/logs",

		IncomingRequestID: true,
	},
	Env:        readEnv,
	Validate:   validate,
	Start:      start,
	Stop:       stop,
	Middleware: requests,
	Describe:   func(st *state) string { return st.about },
	Logger:     func(st *state) *slog.Logger { return st.logger },
})

func init() {
	testhook.Handler = func(ctx context.Context) slog.Handler {
		st, err := module.From(ctx)
		if err != nil {
			return nil
		}
		return st.logger.Handler()
	}
}

func readEnv(c *Config, env *origo.Env) {
	if v := env.String("LEVEL", ""); v != "" {
		level, packages, err := parseLevels(v)
		if err != nil {
			c.invalid = append(c.invalid, fmt.Errorf("LOG_LEVEL: %w", err))
		}
		c.Level, c.Levels = level, packages
	}
	c.Format = strings.ToLower(env.String("FORMAT", c.Format))
	c.Path = env.String("DAILY_PATH", c.Path)
	c.Days = env.Int("DAILY_DAYS", c.Days)
	c.IncomingRequestID = env.Bool("INCOMING_REQUEST_ID", c.IncomingRequestID)

	names := []string{Stderr}
	if list := env.List("CHANNEL"); list != nil {
		names = list
	}
	c.Channels = nil
	for _, name := range names {
		c.Channels = append(c.Channels, readChannel(c, env, strings.ToLower(name)))
	}
	// A channel that LOG_CHANNEL leaves out may keep its variables in .env.
	for _, name := range builtin {
		if !slices.ContainsFunc(c.Channels, func(ch Channel) bool { return ch.Name == name }) {
			readChannel(c, env, name)
		}
	}
}

func readChannel(c *Config, env *origo.Env, name string) Channel {
	ch := Channel{Name: name}
	prefix := strings.ToUpper(strings.ReplaceAll(name, "-", "_"))
	if v := env.String(prefix+"_LEVEL", ""); v != "" {
		level, err := parseLevel(v)
		if err != nil {
			c.invalid = append(c.invalid, fmt.Errorf("LOG_%s_LEVEL: %w", prefix, err))
		}
		ch.Level = level
	}
	if slices.Contains(builtin, name) {
		ch.Format = strings.ToLower(env.String(prefix+"_FORMAT", ""))
	}
	return ch
}

var errLevel = errors.New("use debug, info, warning or error, and package=level entries in LOG_LEVEL only")

// parseLevels parses "info,github.com/acme/shop/billing=debug". Without a level
// of its own, the list keeps info.
func parseLevels(s string) (slog.Level, map[string]slog.Level, error) {
	level, packages, found := slog.LevelInfo, map[string]slog.Level{}, false
	for entry := range strings.SplitSeq(s, ",") {
		name, value, isPackage := strings.Cut(entry, "=")
		name = strings.TrimSpace(name)
		if !isPackage {
			if name == "" {
				continue
			}
			value = name
		}
		l, err := parseLevel(value)
		if err != nil {
			return slog.LevelInfo, nil, err
		}
		switch _, repeated := packages[name]; {
		case isPackage && (name == "" || repeated):
			return slog.LevelInfo, nil, errors.New("each package=level entry needs its own package")
		case isPackage:
			packages[name] = l
		case found:
			return slog.LevelInfo, nil, errors.New("only one entry can be without a package")
		default:
			level, found = l, true
		}
	}
	return level, packages, nil
}

// parseLevel also accepts the level names of Laravel, which has more of them.
func parseLevel(s string) (slog.Level, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "debug":
		return slog.LevelDebug, nil
	case "info", "notice":
		return slog.LevelInfo, nil
	case "warning", "warn":
		return slog.LevelWarn, nil
	case "error", "critical", "alert", "emergency":
		return slog.LevelError, nil
	}
	return slog.LevelInfo, errLevel
}

func validate(cfg Config) error {
	errs := slices.Clone(cfg.invalid)
	names := slices.Clone(builtin)
	for _, d := range cfg.Drivers {
		switch {
		case d.Name == "" || strings.Trim(d.Name, "abcdefghijklmnopqrstuvwxyz0123456789_-") != "":
			errs = append(errs, fmt.Errorf("the driver name %q must be lower case letters, digits, - and _", d.Name))
		case slices.Contains(names, d.Name):
			errs = append(errs, fmt.Errorf("there are two channels named %s", d.Name))
		case d.Open == nil:
			errs = append(errs, fmt.Errorf("the driver %s has no Open", d.Name))
		}
		names = append(names, d.Name)
	}
	if len(cfg.Channels) == 0 {
		errs = append(errs, errors.New("no channel is configured"))
	}
	var used []string
	for _, ch := range cfg.Channels {
		switch format := cfg.format(ch); {
		case !slices.Contains(names, ch.Name):
			errs = append(errs, fmt.Errorf("LOG_CHANNEL: unknown channel %q (available: %s)", ch.Name, strings.Join(names, ", ")))
		case slices.Contains(used, ch.Name):
			errs = append(errs, fmt.Errorf("LOG_CHANNEL lists %s twice", ch.Name))
		case format != Text && format != JSON:
			errs = append(errs, fmt.Errorf("the format of the channel %s must be text or json (LOG_FORMAT, LOG_<CHANNEL>_FORMAT)", ch.Name))
		}
		used = append(used, ch.Name)
	}
	if cfg.Days < 0 {
		errs = append(errs, errors.New("LOG_DAILY_DAYS must not be negative"))
	}
	if cfg.Path == "" && slices.Contains(used, Daily) {
		errs = append(errs, errors.New("the daily channel needs LOG_DAILY_PATH"))
	}
	return errors.Join(errs...)
}

func (c Config) format(ch Channel) string { return cmp.Or(ch.Format, c.Format, Text) }

type state struct {
	logger  *slog.Logger
	about   string
	closers []io.Closer

	incomingRequestID bool
}

func start(cfg Config) (_ *state, err error) {
	st := &state{incomingRequestID: cfg.IncomingRequestID}
	defer func() {
		if err != nil {
			err = errors.Join(err, st.close())
		}
	}()
	var channels []slog.Handler
	var about []string
	var packages *packageCache
	if len(cfg.Levels) > 0 {
		packages = &packageCache{levels: cfg.Levels}
	}
	var minBase slog.Level
	for i, ch := range cfg.Channels {
		base := cfg.Level
		if ch.Level != nil {
			base = ch.Level.Level()
		}
		if i == 0 || base < minBase {
			minBase = base
		}
		h := levels{base: base, lowest: base, packages: packages}
		for _, l := range cfg.Levels {
			h.lowest = min(h.lowest, l)
		}
		if h.Handler, err = st.open(cfg, ch, h.lowest); err != nil {
			return nil, fmt.Errorf("the channel %s: %w", ch.Name, err)
		}
		channels = append(channels, h)
		about = append(about, ch.Name+" ("+levelName(base)+")")
	}
	var h slog.Handler = slog.NewMultiHandler(channels...)
	if cfg.Handler != nil {
		if h = cfg.Handler(h); h == nil {
			return nil, errors.New("the function in Config.Handler returned nil")
		}
	}
	root := newHandler(h)
	// Config.Handler may keep what every channel drops.
	if cfg.Handler == nil {
		root.packages, root.minBase = packages, minBase
	}
	st.logger = slog.New(root)
	st.about = strings.Join(about, ", ")
	return st, nil
}

// open returns the handler of a channel and adds what it must close to st. No
// handler here may write through slog's or log's default logger, which Run makes
// this one: that would deadlock.
func (st *state) open(cfg Config, ch Channel, level slog.Level) (slog.Handler, error) {
	var w io.Writer
	switch ch.Name {
	case Stderr:
		w = os.Stderr
	case Stdout:
		w = stdout(os.Args)
	case Daily:
		// Opened now, so that a directory that can't be written fails startup.
		file := &dailyFile{dir: cfg.Path, days: cfg.Days}
		if err := file.start(); err != nil {
			return nil, err
		}
		st.closers = append(st.closers, file)
		w = file
	default:
		i := slices.IndexFunc(cfg.Drivers, func(d Driver) bool { return d.Name == ch.Name })
		h, err := cfg.Drivers[i].Open(level)
		if err != nil {
			return nil, err
		}
		if h == nil {
			return nil, errors.New("the driver opened no handler")
		}
		if c, ok := h.(io.Closer); ok {
			st.closers = append(st.closers, c)
		}
		return h, nil
	}
	if cfg.format(ch) == JSON {
		return ownKeys{slog.NewJSONHandler(w, &slog.HandlerOptions{Level: level, ReplaceAttr: jsonAttr})}, nil
	}
	return ownKeys{slog.NewTextHandler(w, &slog.HandlerOptions{Level: level})}, nil
}

// stdout is where the channel of that name writes. With arguments, Run executes
// one command, whose result, or MCP messages, own the standard output.
func stdout(args []string) *os.File {
	if len(args) > 1 {
		return os.Stderr
	}
	return os.Stdout
}

func (st *state) close() error {
	var errs []error
	for _, c := range st.closers {
		errs = append(errs, c.Close())
	}
	return errors.Join(errs...)
}

// stop gives up on a driver whose Close outlasts ctx, which Close does not take.
func stop(ctx context.Context, st *state) error {
	closed := make(chan error, 1)
	go func() { closed <- st.close() }()
	select {
	case err := <-closed:
		return err
	case <-ctx.Done():
		return fmt.Errorf("closing the channels: %w", ctx.Err())
	}
}
