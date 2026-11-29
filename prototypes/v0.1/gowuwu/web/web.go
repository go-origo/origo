// Package web connects commands to HTTP. It uses only gowuwu's public API.
package web

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/gowuwu/gowuwu"
)

// App is a ready-made app for programs that only need HTTP.
type App struct {
	gowuwu.App[App]
	Routes[App]
}

// New creates an App. With more extensions, declare your own App type instead.
func New(configs ...any) *App { return gowuwu.NewApp[App](configs...) }

// Config is for gowuwu.NewApp. Every field is optional.
type Config struct {
	Addr           string // for Run: $PORT, or :8080
	OpenAPI        string // the path of the document: /openapi.json
	NoOpenAPI      bool
	Title, Version string // of the document: the Go module's
}

// Routes connects commands to HTTP. It exposes nothing until a command has a route.
type Routes[S any] struct{ gowuwu.Ext[S] }

func (r *Routes[S]) Get(path string) *S    { return r.SetCommand(route{"GET", path, false}) }
func (r *Routes[S]) Post(path string) *S   { return r.SetCommand(route{"POST", path, false}) }
func (r *Routes[S]) Put(path string) *S    { return r.SetCommand(route{"PUT", path, false}) }
func (r *Routes[S]) Patch(path string) *S  { return r.SetCommand(route{"PATCH", path, false}) }
func (r *Routes[S]) Delete(path string) *S { return r.SetCommand(route{"DELETE", path, false}) }

// Path goes before every route below.
func (r *Routes[S]) Path(path string) *S {
	if r.IsCommand() {
		return r.Fail("works on the app or on a group: write the whole path in Get, Post...")
	}
	return r.Set(prefix(path))
}

// Status replaces the status of a command's route: 200, or 204 without output.
func (r *Routes[S]) Status(code int) *S { return r.SetCommand(Status(code)) }

// Middleware adds net/http middleware to every route below.
func (r *Routes[S]) Middleware(m ...func(http.Handler) http.Handler) *S {
	return r.Append(middleware(m))
}

// Handle adds a plain net/http handler. Every rule above applies to it. It isn't a command,
// so it can start commands, as a channel's endpoint does.
func (r *Routes[S]) Handle(pattern string, h http.Handler) *S {
	method, path, ok := strings.Cut(pattern, " ")
	if !ok {
		method, path = "", pattern
	}
	cmd := r.Endpoint("http", func(ctx context.Context) error {
		x := ctx.Value(exchangeKey{}).(*exchange)
		defer func() { // the framework would log it as a failure
			if p := recover(); p == http.ErrAbortHandler {
				x.aborted = true
			} else if p != nil {
				panic(p)
			}
		}()
		h.ServeHTTP(x.w, x.r.WithContext(ctx))
		return nil
	})
	return r.At(cmd.SetCommand(route{method, path, true}))
}

type exchangeKey struct{}

type exchange struct {
	w       *reply
	r       *http.Request
	aborted bool
}

// reply knows whether the handler has started to answer.
type reply struct {
	http.ResponseWriter
	started bool
}

func (w *reply) WriteHeader(code int) {
	w.started = w.started || code >= 200 || code == http.StatusSwitchingProtocols
	w.ResponseWriter.WriteHeader(code)
}

func (w *reply) Write(b []byte) (int, error) { w.started = true; return w.ResponseWriter.Write(b) }
func (w *reply) Unwrap() http.ResponseWriter { return w.ResponseWriter }
func (w *reply) Flush() {
	w.started = true
	_ = http.NewResponseController(w.ResponseWriter).Flush()
}

func (w *reply) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	w.started = true
	return http.NewResponseController(w.ResponseWriter).Hijack()
}

// Mount adds another channel's handler, such as MCP over HTTP. Only Middleware applies to it,
// because each command it runs has its own rules. For your own handlers, use Handle.
func (r *Routes[S]) Mount(pattern string, h http.Handler) *S {
	if r.IsCommand() {
		return r.Fail("works on the app or on a group")
	}
	s, _ := r.Find[*server]()
	s.mounts = append(s.mounts, mount{r.Here(), pattern, h})
	return r.At(r.Here())
}

// Handler builds the app and returns the routes below this place: the app, a group or one
// command. It opens no port.
func (r *Routes[S]) Handler() (http.Handler, error) {
	here := r.Here()
	if err := here.Build(); err != nil {
		return nil, err
	}
	s, _ := r.Find[*server]()
	return s.handler(here.Commands(), here.IsApp())
}

// Spec returns the OpenAPI document of the routes below this place.
func (r *Routes[S]) Spec() ([]byte, error) {
	here := r.Here()
	if err := here.Build(); err != nil {
		return nil, err
	}
	s, _ := r.Find[*server]()
	return s.spec(here.Commands())
}

type (
	route struct {
		method, path string
		raw          bool
	}
	prefix     string
	middleware []func(http.Handler) http.Handler
	mount      struct {
		at      *gowuwu.Group
		pattern string
		h       http.Handler
	}

	// Status is an HTTP status. An error can carry one: gowuwu.Conflict("...").With(web.Status(402)).
	Status int
)

// ---- building --------------------------------------------------------------

type server struct {
	app       *gowuwu.Group
	cfg       Config
	mounts    []mount
	endpoints map[*gowuwu.Command]*endpoint
	inputs    map[string]from
}

type from struct{ source, where string }

type endpoint struct {
	route
	status int
	params []param
	body   []gowuwu.Field
	source map[string]param // by field name
}

type param struct {
	gowuwu.Field
	from, name string // name is how the client writes it
}

func (*Routes[S]) Extend(app *gowuwu.Group) {
	cfg, _ := app.Config[Config]()
	if cfg.OpenAPI == "" {
		cfg.OpenAPI = "/openapi.json"
	}
	s := &server{app: app, cfg: cfg, endpoints: map[*gowuwu.Command]*endpoint{}, inputs: map[string]from{}}
	app.Set(s) // Handler and Spec find it from any place
	app.Each(s.connect)
	app.Ready(func(cmds []*gowuwu.Command) error {
		if len(s.endpoints) == 0 && len(s.mounts) == 0 {
			return nil
		}
		h, err := s.handler(cmds, true)
		if err == nil {
			app.Start(func(ctx context.Context, _ []*gowuwu.Command) error { return s.serve(ctx, h) })
		}
		return err
	})
}

func (s *server) connect(cmd *gowuwu.Command) error {
	status, hasStatus := cmd.Find[Status]()
	rt, ok := cmd.Find[route]()
	if !ok {
		if hasStatus {
			return errors.New("Status needs a route: add Get, Post...")
		}
		return nil
	}
	var path strings.Builder
	for _, p := range cmd.All[prefix]() {
		path.WriteString(string(p))
	}
	rt.path = path.String() + rt.path
	if rt.path == "" {
		rt.path = "/"
	}
	if !strings.HasPrefix(rt.path, "/") {
		return fmt.Errorf("the path %q must start with /", rt.path)
	}
	e := &endpoint{route: rt, status: int(status)}
	name := strings.TrimSpace(rt.method + " " + rt.path)
	cmd.Expose("http", name)
	s.endpoints[cmd] = e
	if rt.raw {
		cmd.Name = name
		return nil
	}
	if e.status == 0 {
		e.status = 200
		if cmd.Out == nil {
			e.status = 204
		}
	}
	return errors.Join(e.plan(cmd), s.sameSources(cmd, e))
}

// sameSources stops an ID that comes from the path on one route from coming from the
// client's body or query on another one.
func (s *server) sameSources(cmd *gowuwu.Command, e *endpoint) (err error) {
	for _, p := range e.source {
		id := fmt.Sprintf("%v.%s", cmd.In, p.Field.Name)
		old, ok := s.inputs[id]
		if !ok {
			s.inputs[id] = from{p.from, e.method + " " + e.path}
		} else if p.from != old.source && (p.from == "path" || old.source == "path") {
			err = errors.Join(err, fmt.Errorf("%s comes from the %s here, but from the %s in %s: use another input type",
				id, p.from, old.source, old.where))
		}
	}
	return err
}

var wildcard = regexp.MustCompile(`\{(\w+)(?:\.\.\.)?\}`)

func norm(s string) string { return strings.ToLower(strings.NewReplacer("_", "", "-", "").Replace(s)) }

// plan decides where every input field comes from.
func (e *endpoint) plan(cmd *gowuwu.Command) error {
	var errs []error
	fail := func(f string, a ...any) { errs = append(errs, fmt.Errorf(f, a...)) }
	e.source = map[string]param{}
	found := map[string]string{}
	for _, f := range cmd.Fields {
		id := fmt.Sprintf("%v.%s", cmd.In, f.Name)
		p := param{Field: f, name: f.Name}
		for _, from := range []string{"path", "query", "header", "cookie", "body"} {
			if tag, ok := f.Tag.Lookup(from); ok {
				if p.from != "" {
					fail("%s has both %s and %s tags: keep one", id, p.from, from)
				}
				p.from = from
				if tag != "" {
					p.name = tag
				}
			}
		}
		inPath := false
		for _, w := range wildcard.FindAllStringSubmatch(e.path, -1) {
			if norm(w[1]) == norm(p.name) && (p.from == "" || p.from == "path") {
				if found[w[1]] != "" {
					fail("{%s} matches %s and %s: rename one", w[1], found[w[1]], id)
				}
				p.from, p.name, found[w[1]], inPath = "path", w[1], id, true
			}
		}
		if p.from == "path" && !inPath {
			fail("%s must come from the path, but the path has no {%s}", id, p.name)
		}
		if p.from == "" {
			p.from = "body"
			if e.method == "GET" || e.method == "DELETE" {
				p.from = "query"
			}
		}
		if p.from == "body" {
			if p.name != f.Name {
				fail("%s: use the json tag to rename a body field", id)
			}
			e.body = append(e.body, f)
		} else {
			if !f.Textual() {
				fail("%s (%v) can't be read from the %s: use a simple type or add `body:\"\"`", id, f.Type, p.from)
			}
			e.params = append(e.params, p)
		}
		e.source[f.Name] = p
	}
	for _, w := range wildcard.FindAllStringSubmatch(e.path, -1) {
		if found[w[1]] == "" {
			in := "the command's input"
			if cmd.In != nil {
				in = cmd.In.String()
			}
			fail("the path has {%s}, but %s has no field for it", w[1], in)
		}
	}
	return errors.Join(errs...)
}

var position = regexp.MustCompile(` \(registered at [^)]*\)`)

func (s *server) handler(cmds []*gowuwu.Command, whole bool) (_ http.Handler, err error) {
	mux := http.NewServeMux()
	add := func(pattern, at string, wraps []middleware, h http.Handler) {
		defer func() {
			if r := recover(); r != nil {
				err = errors.Join(err, fmt.Errorf("%s: %s", at, position.ReplaceAllString(fmt.Sprint(r), "")))
			}
		}()
		for _, m := range slices.Backward(slices.Concat(wraps...)) {
			h = m(h)
		}
		mux.Handle(pattern, h)
	}
	routes := false
	for _, cmd := range cmds {
		if e := s.endpoints[cmd]; e != nil {
			pattern, _ := cmd.Exposed("http")
			routes = routes || !e.raw
			if !e.raw && strings.HasSuffix(pattern, "/") {
				pattern += "{$}" // a command answers only its own path
			}
			add(pattern, cmd.At, cmd.All[middleware](), e.handler(cmd))
		}
	}
	for _, m := range s.mounts {
		if !whole {
			break // a smaller Handler has only its commands
		}
		method, path, ok := strings.Cut(m.pattern, " ")
		if !ok {
			method, path = "", m.pattern
		}
		for _, p := range slices.Backward(m.at.All[prefix]()) {
			path = string(p) + path
		}
		add(strings.TrimSpace(method+" "+path), "Mount", m.at.All[middleware](), m.h)
	}
	if whole && routes && !s.cfg.NoOpenAPI {
		pre, _ := s.app.Find[prefix]()
		add("GET "+string(pre)+s.cfg.OpenAPI, "OpenAPI", s.app.All[middleware](), http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			b, err := s.spec(cmds)
			if err != nil {
				problem(w, nil, err)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(b)
		}))
	}
	if err != nil {
		return nil, err
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, pattern := mux.Handler(r); pattern == "" {
			miss := discard{w.Header(), new(int)} // 404, or 405 with its Allow header
			mux.ServeHTTP(miss, r)
			problem(w, nil, gowuwu.NotFound(strings.ToLower(http.StatusText(*miss.status))).With(Status(*miss.status)))
			return
		}
		mux.ServeHTTP(w, r)
	}), nil
}

type discard struct {
	h      http.Header
	status *int
}

func (d discard) Header() http.Header         { return d.h }
func (d discard) Write(b []byte) (int, error) { return len(b), nil }
func (d discard) WriteHeader(code int)        { *d.status = code }

// serve is what Run starts.
func (s *server) serve(ctx context.Context, h http.Handler) error {
	srv := &http.Server{Addr: ":8080", Handler: h, ReadHeaderTimeout: 5 * time.Second}
	if p := os.Getenv("PORT"); p != "" {
		srv.Addr = ":" + p
	}
	if s.cfg.Addr != "" {
		srv.Addr = s.cfg.Addr
	}
	failed := make(chan error, 1)
	go func() {
		slog.Info("listening", "addr", srv.Addr)
		failed <- srv.ListenAndServe()
	}()
	select {
	case err := <-failed:
		return err
	case <-ctx.Done():
	}
	grace, done := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer done()
	return srv.Shutdown(grace)
}
