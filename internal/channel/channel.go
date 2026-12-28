// Package channel defines internal transport contracts shared between core origo
// and its first-party channel packages (web, cli, mcp).
//
// Because it lives under internal/, external packages cannot import it or
// construct a channel.Key, keeping the Channel interface sealed to origo.
package channel

import (
	"context"
	"net/http"
	"reflect"
)

// Key is an unforgeable capability token required by methods that only
// first-party origo channels may implement or invoke.
type Key struct{}

// JobError is the error of a job that ran, and failed, inside the call that dispatched it,
// as with QUEUE_DRIVER=sync. Any other error of a dispatch means that the job was not taken.
type JobError struct{ Err error }

func (e JobError) Error() string { return e.Err.Error() }

// Unwrap returns the error of the job.
func (e JobError) Unwrap() error { return e.Err }

// NewApp is set by core. It configures self, a pointer to the user's App, with the
// channels, app values and event dispatcher, then calls setup, unless nil, with a
// *core.App after the extensions' Setup. It reports false for a non-struct app.
// This keeps the constructor internal. Package boot supplies the typed wrappers.
var NewApp func(self any, channels []any, values map[any]any, events any, setup func(app any) error) bool

// ResponseHeader records a single response header mutation from core.SetResponseHeader or AddResponseHeader.
type ResponseHeader struct {
	Name, Value string
	Add         bool
}

// ResponseHeaderSink records response headers without allocating a per-request closure.
type ResponseHeaderSink interface {
	WriteResponseHeader(name, value string, add bool)
}

// Raw carries a single input field value as received by a channel:
// either raw JSON bytes (JSON body / MCP arguments / CLI non-textual flag),
// one or more plain text strings (query, path, header, cookie, CLI args),
// a single unboxed text string (when HasSingle is true),
// or a value already decoded into the declared Go field type.
type Raw struct {
	JSON      []byte
	Text      []string
	Value     reflect.Value
	Single    string
	HasSingle bool
}

// Request supplies input values and transport hooks for a single command invocation from a channel.
type Request struct {
	// OnRawError observes errors before translation and replaces core error logging.
	// Released channel modules set it; OnError replaces it.
	OnRawError func(error)
	// OnError gets the error of the command before translation, with the ctx of the
	// invocation. The channel then reports it itself, with core.Info.ReportFailure.
	OnError func(context.Context, error)
	// Read retrieves a normal input field by its canonical json name.
	Read func(field string) (Raw, bool, error)
	// ReadBody lazily returns raw JSON object bytes when all inputs come from the JSON body.
	ReadBody func() ([]byte, error)
	// CheckEmpty checks unused input after middleware and resolvers have run.
	CheckEmpty func() error
	// Outside retrieves values bound exclusively from transport-specific
	// sources ("header", "cookie", or "flag").
	Outside func(kind, name string) ([]string, bool)
	// RemoteAddr is the client's address, as in http.Request.RemoteAddr. Channels that
	// leave it empty may put it in the context under RemoteAddrKey.
	RemoteAddr string
	// ResponseHeader sets or appends a response header when supported by the channel.
	ResponseHeader func(name, value string, add bool)
	// ResponseHeaderSink is an optional allocation-free sink preferred over ResponseHeader when non-nil.
	ResponseHeaderSink ResponseHeaderSink
	// Confirm prompts the user for interactive confirmation before executing the command.
	Confirm func(prompt string) error
}

// FileExporter is optionally implemented by channels (such as grpc) that describe
// the app in files of their own format. The proto:dump built-in writes them,
// named by their relative, slash-separated paths.
type FileExporter interface {
	ExportFiles(Key) (map[string][]byte, error)
}

// HTTPMounter is optionally implemented by channels (such as mcp) that can
// mount an http.Handler directly onto the web server's mux.
type HTTPMounter interface {
	MountHTTP(Key) (path string, handler http.Handler)
}

// HTTPDrainer is optionally implemented by HTTPMounter channels whose connections outlive
// net/http's Server.Shutdown, such as hijacked WebSocket connections. The web channel calls
// DrainHTTP once when shutdown begins: the channel stops taking new work, lets running work
// finish, then returns from its handlers. Request contexts are canceled only when the web
// ShutdownTimeout expires.
type HTTPDrainer interface {
	DrainHTTP(Key)
}

// ModuleHandler is the handler of a web.Mount that an origo module added, so that
// a Build error and route:list name the module.
type ModuleHandler struct {
	http.Handler
	Module string
}

// HTTPReceiver is implemented by the web channel to mount HTTPMounter
// channels in a second phase after every channel's Attach has completed.
type HTTPReceiver interface {
	Mount(Key, []HTTPMounter) error
}

// ConfigReader is optionally implemented by the configuration of a module that depends on
// the configuration of another one, as that of origo/feature does on whether the app has a
// database. origo calls it before Module.Validate, with a function that returns a pointer to
// the final configuration of type t, or nil when no module has it.
type ConfigReader interface {
	ReadConfig(_ Key, of func(t reflect.Type) any)
}

// CloseKey is the app value under which origo stores the func(context.Context)
// error that stops the app's modules. Core.Close calls it.
type CloseKey struct{}

// ClockKey is the app value under which origo stores the app's clock, a
// func() time.Time, when origo.Config.Clock sets one. core.Now reads it.
type ClockKey struct{}

// AppEnvKey is the app value with origo.AppConfig.Env, a string.
type AppEnvKey struct{}

// BrowserSessionKey carries an HTTP session. MCP masks it at its HTTP boundary.
type BrowserSessionKey struct{}

// CallContextKey carries a func(context.Context) context.Context that the ws
// channel applies to the context of each call, before running anything of the app.
type CallContextKey struct{}

// ConnectionSessionKey carries the ConnectionSession of a request, for the ws channel to
// close the connection when its session ends.
type ConnectionSessionKey struct{}

// ConnectionSession is the session a WebSocket handshake came with.
type ConnectionSession struct {
	ID   string
	User string // of session.SetUser, or ""
	// Check returns the ctx to read the session from and whether it still holds, or an
	// error when that can't be told.
	Check func(context.Context) (context.Context, bool, error)
}

// ReportersKey is the app value under which origo stores the app's Reporters.
type ReportersKey struct{}

// Reporters is what the app does with the errors that core reports.
type Reporters struct {
	Ignore func(error) bool // nil ignores none
	Report []func(context.Context, error)
}

// CloseConnectionsKey is the app value under which origo stores the func(context.Context,
// string) error that closes the WebSocket connections with a key, on every instance.
type CloseConnectionsKey struct{}

// SessionConnections is the key of the connections opened with a session.
func SessionConnections(id string) string { return "session:" + id }

// UserConnections is the key of the connections opened with any session of a user.
func UserConnections(id string) string { return "user:" + id }

// MCPMatchKey carries a func(*http.Request) bool for the mounted MCP endpoint.
type MCPMatchKey struct{}
