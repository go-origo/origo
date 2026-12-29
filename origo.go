// Package origo creates and runs an application described by one Options value.
// Use Run in main for the common one-liner, or New to get the built *S back without
// running it (for tests, custom lifecycle and cleanup, or mounting web.Handler).
//
// Channels lists everything that can call the app; what is not listed is not there. The zero
// fields of a channel's configuration select its defaults.
// A Laravel-style layout keeps main.go to one line:
//
//	// main.go
//	func main() { origo.Run(bootstrap.Options()) }
//
//	// bootstrap/app.go
//	func Options() origo.Options[app.App] {
//		return origo.Options[app.App]{
//			Name:    "todos",
//			Version: "1.0.0",
//			Channels: []core.Channel{
//				web.New(web.Config{Docs: &web.DocsConfig{}}),
//				cli.New(cli.Config{}),
//				mcp.New(mcp.Config{Path: "/mcp"}),
//			},
//			Configure: func(cfg *origo.Config, env *origo.Env) {
//				origo.Section[hash.Config](cfg).Bcrypt.Cost = 13
//			},
//			Routes: routes.Register,
//		}
//	}
//
// Packages that need configuration, such as origo/hash, register a Module instead
// of asking the app to build and wire an object: importing them is enough, .env and
// Configure (through Section) adjust them, and commands reach them from ctx.
// Commands read the app's own settings with AppOf, and build links with URL and FrontendURL.
//
// # Deploying
//
// origo add docker writes the Dockerfile. The one image has every role an app needs, with
// the variables of .env.production. Docker keeps quotes around their values, so write none:
//
//	docker run --rm --env-file .env.production shop migrate --yes
//	docker run -p 8080:8080 --env-file .env.production -e QUEUE_QUEUES=default=0 shop
//	docker run --stop-timeout 40 --env-file .env.production shop queue:work
//
// The first is the release step, before the new version starts. The second serves and,
// with QUEUE_QUEUES=default=0, leaves the jobs to the third, a worker. Name every queue of
// the app there, as in default=0,mail=0; where Configure sets the queues, the variable is
// ignored. On SIGTERM a worker
// lets its jobs finish for QUEUE_SHUTDOWN_TIMEOUT, 30 seconds by default, so the platform
// must wait longer before it kills it: Docker waits 10 seconds unless told otherwise.
//
// Point the platform's health check at web.Config.Health. A platform that sets PORT needs
// nothing else: without HTTP_ADDR, the app listens there, and the image sets HTTP_HOST to
// 0.0.0.0, every interface. It also sets HTTP_DOCS=false, which turns the docs off. Run
// deploy:check in the image to see what the configuration still lacks.
//
// The file of a SQLite database goes away with its container: keep it in a volume on the
// working directory of the image, with -v shop-data:/home/nonroot in every command.
//
// # Inspecting
//
// An error of a command that clients only see as the internal one is reported once, on
// every channel: it is logged, then passed to Config.Errors.Report and to the modules that
// take errors, such as origo/sentry. Report does the same for an error the app handles, and
// Errors lists what else is reported.
//
// Every app also answers route:list, route:show, manifest:dump, about and env:check,
// even without a CLI channel, to describe its commands and configuration without
// serving them; see Builtin.
package origo

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"reflect"
	"slices"
	"time"

	"github.com/go-origo/origo/cli"
	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/cron"
	"github.com/go-origo/origo/internal/boot"
	"github.com/go-origo/origo/internal/channel"
	"github.com/go-origo/origo/mcp"
	"github.com/go-origo/origo/web"
	"github.com/go-origo/origo/ws"
)

// AppConfig holds settings shared by every channel. Each value fills the matching
// channel field only when that field is empty.
type AppConfig struct {
	Name        string // web Title, mcp Name, cli Name
	Version     string // web Version, mcp Version
	Description string // web Description
	// Env names the environment the app runs in, such as "local", "staging" or
	// "production", from APP_ENV. deploy:check expects "production", the commands of
	// origo/database/migrate ask before they write there or where it is empty, cron leaves
	// out a warning about the memory cache for "local" and "testing", and modules see it in
	// Module.Defaults.
	Env string
	// URL is the public address of the app, from APP_URL: http or https, with an optional
	// path. The default, http://localhost with the port of HTTP_ADDR (8080 without an HTTP
	// channel), is right only for local work, so deploy:check warns about it. The default is
	// set after Configure, which sees "". Build links with the function URL.
	URL string
	// FrontendURL is the public address of the frontend, from APP_FRONTEND_URL, and by
	// default URL. Build links with the function FrontendURL.
	FrontendURL string
}

type appConfigKey struct{}

// AppOf returns the AppConfig of the app running the invocation ctx belongs to,
// after the APP_* variables and Configure, so a command reads the app's name, version
// or addresses without having them wired in:
//
//	app, err := origo.AppOf(ctx)
//	// app.Version
//
// It fails when ctx comes from outside an invocation, such as context.Background.
func AppOf(ctx context.Context) (AppConfig, error) { return appOf(ctx, "AppOf") }

func appOf(ctx context.Context, caller string) (AppConfig, error) {
	v, ok := core.AppValue(ctx, appConfigKey{})
	if !ok {
		return AppConfig{}, fmt.Errorf("origo: %s: ctx is not from a command of an origo app", caller)
	}
	return v.(AppConfig), nil
}

// Migration is one schema change, which database/migrate, where it has the same name, runs.
type Migration struct {
	// Name is YYYY_MM_DD_HHMMSS_description, a UTC time and lower snake
	// case words.
	Name string
	// Run applies the change through db, model and schema calls on ctx.
	Run func(ctx context.Context) error
	// NoTransaction runs Run outside a transaction.
	NoTransaction bool
}

// Seeder fills tables with data, such as system rows. Prefer upserts or
// unique constraints so that a seeder can run again.
type Seeder struct {
	Name string
	Run  func(ctx context.Context) error
}

// Config configures an application. The settings of its modules are in Section.
type Config struct {
	AppConfig
	// Channels lists everything that can call the app: web.New, cli.New, mcp.New, ws.New,
	// cron.New, and those of other modules, such as queue.New and grpc.New. A channel that is
	// not listed is not there. The environment, such as HTTP_ADDR, and Configure, through
	// Section, change the configuration of origo's own channels.
	Channels []core.Channel
	// Migrations are the schema changes of the app, usually migrations.All, and Seeders fill
	// its tables. An app that sets one of them, even to an empty list, has the commands
	// migrate, migrate:status, db:seed and migrate:fresh of database/migrate.
	Migrations []Migration
	Seeders    []Seeder
	// Broker carries events exposed by WS subscriptions or listed in Broadcast.
	Broker core.Broker
	// Broadcast allows publishing specific events without a local WS route, for example from a worker.
	Broadcast []core.EventSpec
	// Clock is the time core.Now returns in the app's invocations, and the time
	// schedule:list computes next runs from. Nil uses time.Now. Tests set it with
	// origotest.FreezeTime; it must be safe for concurrent use.
	Clock func() time.Time
	// Errors configures which unexpected errors are reported, and where to.
	Errors Errors

	// http to cron are copies of the configurations of origo's own channels in Channels, nil
	// for one that is not there. origins holds the channels they come from.
	http    *web.Config
	cli     *cli.Config
	mcp     *mcp.Config
	ws      *ws.Config
	cron    *cron.Config
	origins [5]core.Channel

	// sections holds each registered Module's configuration, by type, for Section.
	sections map[reflect.Type]any
	errs     []error
}

// clone returns a copy of Config with its own lists and channel configurations, so
// environment overrides and Configure never change the caller's.
func (c Config) clone() Config {
	out := c
	out.sections, out.errs = nil, nil
	out.Broadcast = slices.Clone(c.Broadcast)
	out.Channels = slices.Clone(c.Channels)
	out.Migrations, out.Seeders = slices.Clone(c.Migrations), slices.Clone(c.Seeders)
	out.readChannels()
	return out
}

// readChannels updates http to cron from Channels. The configuration of a channel that was
// already there keeps its changes.
func (c *Config) readChannels() {
	readChannel[*web.Server](c.Channels, &c.http, &c.origins[0])
	readChannel[*cli.CommandLine](c.Channels, &c.cli, &c.origins[1])
	readChannel[*mcp.Server](c.Channels, &c.mcp, &c.origins[2])
	readChannel[*ws.Server](c.Channels, &c.ws, &c.origins[3])
	readChannel[*cron.Scheduler](c.Channels, &c.cron, &c.origins[4])
}

func readChannel[T interface {
	core.Channel
	comparable
	Config(channel.Key) C
}, C any](chs []core.Channel, cfg **C, origin *core.Channel) {
	var none T
	for _, ch := range chs {
		if t, ok := ch.(T); ok && t != none {
			if *origin != ch {
				given := t.Config(channel.Key{})
				*cfg, *origin = &given, ch
			}
			return
		}
	}
	*cfg, *origin = nil, nil
}

// channels returns the channels of the app: origo's own, rebuilt with their final
// configuration, in a fixed order, then the others. A second one of a kind stays in the
// list, so that the app build reports it.
func (c Config) channels() []core.Channel {
	var chs []core.Channel
	if c.http != nil {
		cfg := *c.http
		cfg.Title = cmp.Or(cfg.Title, c.Name)
		cfg.Version = cmp.Or(cfg.Version, c.Version)
		cfg.Description = cmp.Or(cfg.Description, c.Description)
		chs = append(chs, web.New(cfg))
	}
	if c.cli != nil {
		cfg := *c.cli
		cfg.Name = cmp.Or(cfg.Name, c.Name)
		chs = append(chs, cli.New(cfg))
	}
	if c.mcp != nil {
		cfg := *c.mcp
		cfg.Name = cmp.Or(cfg.Name, c.Name)
		cfg.Version = cmp.Or(cfg.Version, c.Version)
		chs = append(chs, mcp.New(cfg))
	}
	if c.ws != nil {
		chs = append(chs, ws.New(*c.ws))
	}
	if c.cron != nil {
		chs = append(chs, cron.New(*c.cron))
	}
	origins := c.origins
	for _, ch := range c.Channels {
		if i := slices.IndexFunc(origins[:], func(o core.Channel) bool { return o != nil && o == ch }); i >= 0 {
			origins[i] = nil
			continue
		}
		chs = append(chs, ch)
	}
	return chs
}

// Options describes a whole application: its extensions, its configuration, its
// environment overrides and its commands.
type Options[S any] struct {
	// App is the application value with its extensions configured. Its zero value is
	// fine when the extensions need no configuration. S must be a struct that embeds
	// core.Core[S] by value.
	App S
	// Config is embedded, so an app writes its fields here: Name, Channels and the others.
	Config
	// Env supplies environment variables that override enabled channel settings in
	// Config and are passed to Configure. When nil, New and Run read the process
	// environment and a .env file in the working directory (process variables win), and
	// without HTTP_ADDR the PORT of the process and HTTP_HOST replace those parts of Addr.
	// Pass NewEnv(nil) in tests to ignore the process environment and .env.
	Env *Env
	// EnvPrefix prepends a prefix (such as "TODOAPP_") to every built-in environment
	// variable name applied to Config.
	EnvPrefix string
	// Configure adjusts Config after built-in environment overrides are applied,
	// receiving the same *Env. Errors recorded on env fail New and Run.
	//
	// List the channels in Channels and use Configure only to change their settings, with
	// Section: a channel that Configure itself adds or replaces does not get the variables
	// of the environment, such as HTTP_ADDR, and Section does not find one it adds.
	Configure func(cfg *Config, env *Env)
	// Routes registers the commands. It may be nil.
	Routes func(*S)

	// setLogger makes the modules' logger the default one. Only Run sets it.
	setLogger bool
}

// New creates the application from o, applies environment overrides, registers
// its commands and builds it without running it. Environment, configuration, and
// wiring errors are returned directly.
func New[S any, P interface {
	*S
	Build() error
}](o Options[S]) (*S, error) {
	a, _, err := create[S, P](o)
	return a, err
}

// create is New that also returns the app's closer, for Run. When Build fails it
// stops the modules before returning.
func create[S any, P interface {
	*S
	Build() error
}](o Options[S]) (*S, *closer, error) {
	a, c, err := build(o)
	if err != nil {
		return nil, nil, err
	}
	// A panicking Build (an OnBuild hook) still stops the started modules.
	done := false
	defer func() {
		if !done {
			_ = c.unwind()
		}
	}()
	err = P(a).Build()
	if err == nil {
		err = reserved(a)
	}
	done = true
	if err != nil {
		return nil, nil, errors.Join(err, c.unwind())
	}
	return a, c, nil
}

// closeTimeout bounds the module Stop calls Run makes after the app stops serving.
const closeTimeout = 30 * time.Second

// Run creates the application from o, registers its commands and runs it with the
// program arguments: one command when there are arguments, otherwise every server
// until SIGINT or SIGTERM. The inspection commands of Builtin, such as route:list,
// answer before the app's own. A module's Logger, such as origo/log's, becomes
// slog's default. On failure it prints the error to stderr and exits
// with core.ExitCode.
func Run[S any, P interface {
	*S
	Build() error
	Run() error
}](o Options[S]) {
	o.setLogger = true
	if ok, code := Builtin[S, P](o, os.Args[1:], os.Stdout, os.Stderr); ok {
		os.Exit(code)
	}
	a, c, err := create[S, P](o)
	if err != nil {
		_, _ = fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(core.ExitCode(err))
	}
	err = P(a).Run()
	// The serving context is canceled by now, so the modules stop under a fresh one.
	ctx, cancel := context.WithTimeout(context.Background(), closeTimeout)
	err = errors.Join(err, c.close(ctx))
	cancel()
	if err != nil {
		_, _ = fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(core.ExitCode(err))
	}
}

// configure resolves the environment overrides, the modules' configuration and
// Configure, then the app's addresses and the modules' Defaults, and validates the modules'
// configuration, without starting anything. It returns the Env it read, whose lookups env:check
// reports, with every error at once.
func configure[S any](o Options[S]) (Config, *Env, error) {
	var env *Env
	if o.Env != nil {
		env = o.Env.clone()
	} else {
		env = ReadEnv("")
	}
	cfg := o.clone() // of its Config
	prefixed := env.WithPrefix(o.EnvPrefix)
	applyEnv(&cfg, prefixed)
	readModules(&cfg, prefixed)
	if o.Configure != nil {
		o.Configure(&cfg, env)
		cfg.readChannels()
	}
	urlErr := resolveURLs(&cfg, prefixed)
	deriveModules(&cfg)
	err := errors.Join(env.Err(), errors.Join(cfg.errs...), urlErr, unreadModuleVars(prefixed), validateModules(&cfg))
	return cfg, env, err
}

// build resolves environment overrides, starts the modules, creates the app and
// registers its routes. For a non-struct S it panics, as any use of the nil app
// would. When it fails or panics after the modules started, it stops them first.
func build[S any](o Options[S]) (_ *S, _ *closer, err error) {
	cfg, _, err := configure(o)
	if err != nil {
		return nil, nil, err
	}
	events, err := core.NewEvents(cfg.Broker, cfg.Broadcast...)
	if err != nil {
		return nil, nil, fmt.Errorf("origo.Config: %w", err)
	}
	values, c, err := startModules(&cfg)
	if err != nil {
		return nil, nil, err
	}
	if o.setLogger && c.logger != nil {
		slog.SetDefault(c.logger)
	}
	// A panic below, from a non-struct S or from Routes, keeps its identity; the
	// modules are stopped first and a Stop failure is dropped in its favor.
	done := false
	defer func() {
		if !done {
			_ = c.unwind()
		}
	}()
	channels := cfg.channels()
	if cfg.ws != nil || cfg.Broker != nil {
		var server *ws.Server
		for _, ch := range channels {
			if s, ok := ch.(*ws.Server); ok {
				server = s
			}
		}
		values[channel.CloseConnectionsKey{}] = ws.Closer(channel.Key{}, server, cfg.Broker)
	}
	setup := func(app *core.App) error { return setupModules(app, values) }
	a := boot.NewWith(o.App, values, events, setup, channels...)
	if a == nil {
		panic(fmt.Sprintf("origo: %T is not a struct that embeds core.Core", o.App))
	}
	if o.Routes != nil {
		o.Routes(a)
	}
	done = true
	return a, c, nil
}
