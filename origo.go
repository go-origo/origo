// Package origo bootstraps an application from one configuration struct.
//
// Config has one pointer field per channel. A nil field leaves that channel out of the
// app; a non-nil one enables it, and its zero fields select the channel's defaults.
// A Laravel-style layout keeps main.go to one line:
//
//	// main.go
//	func main() { origo.Main(bootstrap.Options()) }
//
//	// bootstrap/app.go
//	func Options() origo.Options[app.App] {
//		return origo.Options[app.App]{
//			App:    app.App{Auth: auth.New[app.App](config.Auth())},
//			Config: config.Origo(),
//			Routes: routes.Register,
//		}
//	}
//
//	// config/origo.go
//	func Origo() origo.Config {
//		return origo.Config{
//			App:  origo.AppConfig{Name: "todos", Version: "1.0.0"},
//			HTTP: &web.Config{Addr: "127.0.0.1:8080"},
//			CLI:  &cli.Config{},
//			MCP:  &mcp.Config{Path: "/mcp"},
//		}
//	}
package origo

import (
	"cmp"
	"fmt"
	"os"

	"github.com/go-origo/origo/cli"
	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/cron"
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
}

// Config configures an application and its channels. A nil channel field leaves that
// channel out of the app.
type Config struct {
	App  AppConfig
	HTTP *web.Config
	CLI  *cli.Config
	MCP  *mcp.Config
	WS   *ws.Config
	Cron *cron.Config
	// Channels adds channels from other modules, such as grpc.New, after the ones above.
	// The channels above can only be configured through their own field: passing one
	// here, such as web.New, makes Build fail.
	Channels []core.Channel
}

// channels builds the configured channels in a fixed order: HTTP, CLI, MCP, WS, Cron,
// then Channels. The caller's channel configs are copied, never changed.
func (c Config) channels() []core.Channel {
	var chs []core.Channel
	if c.HTTP != nil {
		cfg := *c.HTTP
		cfg.Title = cmp.Or(cfg.Title, c.App.Name)
		cfg.Version = cmp.Or(cfg.Version, c.App.Version)
		cfg.Description = cmp.Or(cfg.Description, c.App.Description)
		chs = append(chs, web.New(cfg))
	}
	if c.CLI != nil {
		cfg := *c.CLI
		cfg.Name = cmp.Or(cfg.Name, c.App.Name)
		chs = append(chs, cli.New(cfg))
	}
	if c.MCP != nil {
		cfg := *c.MCP
		cfg.Name = cmp.Or(cfg.Name, c.App.Name)
		cfg.Version = cmp.Or(cfg.Version, c.App.Version)
		chs = append(chs, mcp.New(cfg))
	}
	if c.WS != nil {
		chs = append(chs, ws.New(*c.WS))
	}
	if c.Cron != nil {
		chs = append(chs, cron.New(*c.Cron))
	}
	for _, ch := range c.Channels {
		if _, ok := fieldOf[nameOf(ch)]; ok {
			ch = misplaced{ch}
		}
		chs = append(chs, ch)
	}
	return chs
}

// misplaced keeps the channel's name, so a duplicate is still reported, and fails Build.
type misplaced struct{ core.Channel }

func (m misplaced) Attach(channel.Key, *core.Built) error {
	name := m.Name()
	return fmt.Errorf("origo: the %s channel is configured with Config.%s, not Config.Channels", name, fieldOf[name])
}

// fieldOf maps each built-in channel to its Config field.
var fieldOf = map[string]string{"http": "HTTP", "cli": "CLI", "mcp": "MCP", "ws": "WS", "cron": "Cron"}

// nameOf tolerates nil so that core.New, not this package, reports it.
func nameOf(ch core.Channel) string {
	if ch == nil {
		return ""
	}
	return ch.Name()
}

// New configures app with the channels enabled in cfg. S must be a struct that embeds
// core.Core[S] by value. A duplicate or nil entry in cfg.Channels makes Build fail.
func New[S any](app S, cfg Config) *S {
	return core.New(channel.Key{}, app, cfg.channels()...)
}

// Options describes a whole application: its extensions, its configuration and its
// commands.
type Options[S any] struct {
	// App is the application value with its extensions configured. Its zero value is fine
	// when the extensions need no configuration.
	App    S
	Config Config
	// Routes registers the commands. It may be nil.
	Routes func(*S)
}

// Run creates the application from o, registers its commands and runs it with the
// program arguments, as core.Core.Run does.
func Run[S any, P interface {
	*S
	Run() error
}](o Options[S]) error {
	app := New(o.App, o.Config)
	if o.Routes != nil {
		o.Routes(app)
	}
	return P(app).Run()
}

// Main calls Run. On error it prints the error to stderr and exits with core.ExitCode.
func Main[S any, P interface {
	*S
	Run() error
}](o Options[S]) {
	if err := Run[S, P](o); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(core.ExitCode(err))
	}
}
