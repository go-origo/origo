// Package web is the HTTP channel: it serves commands over net/http and
// describes them as an OpenAPI 3.1.0 document.
package web

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/channel"
)

// Mount registers an arbitrary http.Handler on a path or subtree prefix
// (for example "/assets/", "/debug/pprof/", or "/metrics") across all HTTP methods.
type Mount struct {
	Path    string
	Handler http.Handler
}

// NoTimeout disables Config.ReadTimeout, WriteTimeout or IdleTimeout. Other fields reject it.
const NoTimeout time.Duration = -1

// Config configures the HTTP channel. Zero values select the defaults. Invalid
// negative values make Build fail.
//
// Route paths follow the rule shared by web, ws, and mcp: "" selects the channel's default
// route and "-" mounts no route. Spec works whether or not the OpenAPI route is mounted.
// Health has no default route.
//
// Health answers GET and HEAD requests with 200, on any host, before CORS, CrossOrigin and
// Middleware run, so load balancers and container platforms need no credentials. It says
// only that the app has started: it does not check the database, since an outage there
// would make the platform restart every instance. It is not in the OpenAPI document, and a
// GET or HEAD route or a mount on the same path makes Build fail.
type Config struct {
	Addr                  string        // default "127.0.0.1:8080"
	Title                 string        // of the OpenAPI document (default "API")
	Version               string        // of the OpenAPI document (default "0.0.0")
	Description           string        // of the OpenAPI document
	MaxBodyBytes          int64         // default 1 MiB; negative is rejected
	ReadHeaderTimeout     time.Duration // default 5s; cannot be disabled, negative is rejected
	ReadTimeout           time.Duration // default 30s; NoTimeout disables it, other negatives are rejected
	WriteTimeout          time.Duration // default no limit (an exception, so streams and WebSockets stay open); NoTimeout also means no limit, other negatives are rejected
	IdleTimeout           time.Duration // default 60s; NoTimeout disables it, other negatives are rejected
	MaxHeaderBytes        int           // default net/http's 1 MiB; negative is rejected
	ShutdownTimeout       time.Duration // default 10s; cannot be disabled, negative is rejected
	OpenAPIPath           string        // default "/openapi.json"; "-" registers no route
	Docs                  *DocsConfig   // optional interactive OpenAPI UI or custom renderer
	Health                string        // path of the health check, such as "/up"; "" or "-" answers none
	DisableStartupMessage bool          // suppress the startup banner printed when Serve starts
	StartupOutput         io.Writer     // startup banner destination (default: os.Stderr)

	// Mounts registers arbitrary http.Handlers on exact paths or subtree prefixes
	// (for example "/assets/", "/debug/pprof/", or "/metrics") across all HTTP methods.
	Mounts []Mount
	// Middleware wraps the whole mux. Middleware[0] is the outermost. The request
	// context gives it the app's modules and clock (core.Now), as an invocation's does.
	Middleware []func(http.Handler) http.Handler
	// CrossOrigin, when set, rejects cross-origin unsafe requests (CSRF) before any Middleware runs.
	CrossOrigin *http.CrossOriginProtection
	// CORS says which pages on other origins may call the app from a browser. The zero
	// value lets every origin call the paths under /api/, without cookies. It runs before
	// CrossOrigin and Middleware: it answers preflight requests by itself, so they need no
	// OPTIONS route, and adds its headers to every other response, errors, streams, raw
	// Handlers and Mounts included, except the ones a handler or Middleware set. It leaves
	// WebSocket upgrades alone.
	//
	// A Middleware, a raw Handler, a Mount or the service behind a proxy that does CORS of
	// its own under these paths no longer sees preflight requests: move its settings here,
	// or set DisableCORS.
	CORS CORSConfig
	// DisableCORS turns CORS off: no page on another origin can read a response, unless a
	// handler or Middleware sends the headers.
	DisableCORS bool
	// OnReady is called once, with the bound address, when the listener is open.
	OnReady func(addr string)
}

type mountedRoute struct {
	label string
	path  string
}

type paddedCounter struct {
	v atomic.Int64
	_ [56]byte
}

type staticRoute struct {
	ep *endpoint
	h  http.Handler
}

// Server is the HTTP channel. List it in origo.Config.Channels.
type Server struct {
	given             Config // what New received
	cfg               Config
	attached          atomic.Bool
	mux               *http.ServeMux
	mcpPattern        string
	staticRoutes      [7]map[string]staticRoute
	paramRoutes       [7]*routeNode
	disableParam      [7]bool
	paramMountOverlap [7]bool
	mountExact        map[string]bool
	mountSubtrees     []string
	moduleMux         *http.ServeMux // the mounts of modules, or nil without one
	handler           http.Handler
	appContext        func(context.Context) context.Context // adds the app, for core.AppValue
	spec              []byte
	specErr           error
	specOnce          sync.Once
	specBuilt         *core.Built
	specEndpoints     []*endpoint
	paths             map[string]string
	configMounted     bool
	inFlight          [64]paddedCounter
	routeCount        int
	openAPIRoute      string
	docsRoute         string
	mounts            []mountedRoute
	drainers          []channel.HTTPDrainer
	channels          []string
}

// New returns the HTTP channel.
func New(cfg Config) *Server {
	given := cfg
	if cfg.Addr == "" {
		cfg.Addr = "127.0.0.1:8080"
	}
	if cfg.MaxBodyBytes == 0 {
		cfg.MaxBodyBytes = 1 << 20
	}
	if cfg.ReadHeaderTimeout == 0 {
		cfg.ReadHeaderTimeout = 5 * time.Second
	}
	if cfg.ReadTimeout == 0 {
		cfg.ReadTimeout = 30 * time.Second
	}
	if cfg.IdleTimeout == 0 {
		cfg.IdleTimeout = 60 * time.Second
	}
	if cfg.ShutdownTimeout == 0 {
		cfg.ShutdownTimeout = 10 * time.Second
	}
	if cfg.OpenAPIPath == "" {
		cfg.OpenAPIPath = "/openapi.json"
	}
	switch cfg.Health {
	case "":
	case "-":
		cfg.Health = ""
	default:
		cfg.Health = "/" + strings.Trim(cfg.Health, "/")
	}
	return &Server{given: given, cfg: cfg}
}

func (c *Config) validate() error {
	var errs []error
	for _, f := range []struct {
		name    string
		v       int64
		timeout bool
	}{
		{"MaxBodyBytes", c.MaxBodyBytes, false},
		{"MaxHeaderBytes", int64(c.MaxHeaderBytes), false},
		{"ReadHeaderTimeout", int64(c.ReadHeaderTimeout), false},
		{"ReadTimeout", int64(c.ReadTimeout), true},
		{"WriteTimeout", int64(c.WriteTimeout), true},
		{"IdleTimeout", int64(c.IdleTimeout), true},
		{"ShutdownTimeout", int64(c.ShutdownTimeout), false},
	} {
		switch {
		case f.v >= 0, f.timeout && f.v == int64(NoTimeout):
		case f.timeout:
			errs = append(errs, fmt.Errorf("web: %s must be nonnegative or web.NoTimeout", f.name))
		default:
			errs = append(errs, fmt.Errorf("web: %s must be nonnegative", f.name))
		}
	}
	if c.Health != "" && (!isCleanPath(c.Health) || strings.ContainsAny(c.Health, "{}?# ")) {
		errs = append(errs, fmt.Errorf("web: Health %q must be a plain path such as /up", c.Health))
	}
	return errors.Join(errs...)
}

// Config returns the configuration New received, before its defaults. origo.New reads it to
// apply the environment and Options.Configure to a copy.
func (s *Server) Config(channel.Key) Config { return s.given }

// Name is the channel name.
func (*Server) Name() string { return "http" }

// App is any app made by origo.New or origo.Run.
type App interface {
	Channel(channel.Key, string) (core.Channel, error)
}

// Handler builds the app and returns its routes. It opens no port.
//
// Unmatched requests get the mux's 404 or 405 as application/problem+json (codes
// "not_found" and "method_not_allowed"); a 405 keeps its Allow header and a HEAD gets
// no body. Routes, raw Handlers and mounted channels answer for themselves.
//
// Output fields tagged http:"header=..." are written only when non-zero, so an int 0
// or a false sends nothing. Use a pointer field (*int, *bool, ...) to send an explicit
// zero: a nil pointer sends nothing (or the default:"..." tag), a non-nil one always
// sends its value. Headers set with core.SetResponseHeader or core.AddResponseHeader
// are written on success and on every error reply (4xx and 5xx) alike; on errors they
// are applied first, so a header declared on the returned error, such as Retry-After,
// wins over a SetResponseHeader of the same name.
func Handler(app App) (http.Handler, error) {
	s, err := server(app)
	if err != nil {
		return nil, err
	}
	return s.handler, nil
}

// Spec builds the app and returns a copy of its OpenAPI document.
//
// Spec, Handler, Commands and Build all wait for the app's single Build. Never call
// them from an OnBuild or OnOpenAPI hook of the same app: the hook runs inside that
// Build, so the call waits for itself and deadlocks. A hook gets everything it needs
// as its argument (*core.Info or *openapi.Document).
func Spec(app App) ([]byte, error) {
	s, err := server(app)
	if err != nil {
		return nil, err
	}
	s.specOnce.Do(func() {
		if s.specBuilt != nil {
			s.spec, s.specErr = s.document(s.specBuilt, s.specEndpoints)
			s.specBuilt = nil
			s.specEndpoints = nil
		}
	})
	if s.specErr != nil {
		return nil, s.specErr
	}
	return slices.Clone(s.spec), nil
}

func server(app App) (*Server, error) {
	ch, err := app.Channel(channel.Key{}, "http")
	if err != nil {
		return nil, err
	}
	s, ok := ch.(*Server)
	if !ok || s.handler == nil {
		return nil, errors.New("web: the app's http channel is not a *web.Server")
	}
	return s, nil
}
