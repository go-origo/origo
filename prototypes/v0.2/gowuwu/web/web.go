// Package web connects commands to HTTP.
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
	"github.com/gowuwu/gowuwu/internal/channel"
)

// Config is for gowuwu.NewApp. Every field is optional.
type Config struct {
	Addr           string // for Run: $PORT, or :8080
	OpenAPI        string // the path of the document: /openapi.json
	NoOpenAPI      bool
	Title, Version string // of the document: the Go module's
}

// Routes connects commands to HTTP. It exposes nothing until a command has a route.
type Routes[S any] struct{ gowuwu.Ext[S] }

func (r *Routes[S]) Get(path string) *S    { return r.connect("GET", path) }
func (r *Routes[S]) Post(path string) *S   { return r.connect("POST", path) }
func (r *Routes[S]) Put(path string) *S    { return r.connect("PUT", path) }
func (r *Routes[S]) Patch(path string) *S  { return r.connect("PATCH", path) }
func (r *Routes[S]) Delete(path string) *S { return r.connect("DELETE", path) }

func (r *Routes[S]) connect(method, path string) *S {
	return r.Connect(channel.HTTP, route{method, path, false})
}

// Path goes before every route below.
func (r *Routes[S]) Path(path string) *S {
	if r.IsCommand() {
		return r.Fail("works on a branch: write the whole path in Get, Post...")
	}
	return r.Set(prefix(path))
}

// Middleware adds net/http middleware to every route below.
func (r *Routes[S]) Middleware(m ...func(http.Handler) http.Handler) *S {
	return r.Append(middleware(m))
}

// Handle adds a plain net/http handler. Every rule above applies to it. It isn't a command,
// so it can start commands, as a channel's endpoint does.
func (r *Routes[S]) Handle(pattern string, h http.Handler) *S {
	rt := route{path: pattern, raw: true}
	if method, path, ok := strings.Cut(pattern, " "); ok {
		rt.method, rt.path = method, path
	}
	cmd := r.Endpoint(channel.HTTP, rt.pattern, func(ctx context.Context) error {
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
	return r.At(cmd.SetCommand(rt))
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
		return r.Fail("works on a branch or on the whole app")
	}
	s, _ := r.Find[*server]()
	s.mounts = append(s.mounts, mount{r.Here(), pattern, h})
	return r.At(r.Here())
}

// Handler builds the app and returns its routes. It opens no port.
func (r *Routes[S]) Handler() (http.Handler, error) {
	s, err := r.built("Handler")
	if err != nil {
		return nil, err
	}
	return s.handler()
}

// Spec returns the OpenAPI document.
func (r *Routes[S]) Spec() ([]byte, error) {
	s, err := r.built("Spec")
	if err != nil {
		return nil, err
	}
	return s.spec()
}

func (r *Routes[S]) built(method string) (*server, error) {
	if !r.IsApp() {
		return nil, fmt.Errorf("gowuwu: %s works only on the whole app, not on a branch or a command", method)
	}
	s, _ := r.Find[*server]()
	return s, s.app.Build()
}

type (
	route struct {
		method, path string
		raw          bool
	}
	prefix     string
	middleware []func(http.Handler) http.Handler
	mount      struct {
		at      *gowuwu.App
		pattern string
		h       http.Handler
	}
)

// full is the route with the paths of the branches above it. They can't change during Build.
func (rt route) full(cmd *gowuwu.Command) route {
	for _, p := range slices.Backward(cmd.All[prefix]()) {
		rt.path = string(p) + rt.path
	}
	if rt.path == "" {
		rt.path = "/"
	}
	return rt
}

// pattern names a handler, which has no name of its own.
func (rt route) pattern(cmd *gowuwu.Command) string {
	rt = rt.full(cmd)
	return strings.TrimSpace(rt.method + " " + rt.path)
}

// ---- building --------------------------------------------------------------

type server struct {
	app       *gowuwu.App
	cfg       Config
	mounts    []mount
	endpoints map[*gowuwu.Command]*endpoint
	inputs    map[string]from
}

type from struct{ source, where string }

type endpoint struct {
	route
	status   int
	statuses []int
	headers  []string
	params   []param
	body     []gowuwu.Field
	source   map[string]param // by field name
}

type param struct {
	gowuwu.Field
	from, name string // name is how the client writes it
}

func (*Routes[S]) Setup(app *gowuwu.App) {
	cfg := app.Config[Config]()
	if cfg.OpenAPI == "" {
		cfg.OpenAPI = "/openapi.json"
	}
	s := &server{app: app, cfg: cfg, endpoints: map[*gowuwu.Command]*endpoint{}, inputs: map[string]from{}}
	app.Set(s) // Handler and Spec find it from any place
	app.Plan(channel.HTTP, s.plan)
	app.Ready(func() error {
		if len(s.endpoints) == 0 && len(s.mounts) == 0 {
			return nil
		}
		h, err := s.handler()
		if err == nil {
			app.Start(func(ctx context.Context) error { return s.serve(ctx, h) })
		}
		return err
	})
}

func (s *server) plan(cmd *gowuwu.Command) error {
	rt, _ := cmd.Find[route]()
	e := &endpoint{route: rt.full(cmd)}
	if !strings.HasPrefix(e.path, "/") {
		return fmt.Errorf("the path %q must start with /", e.path)
	}
	s.endpoints[cmd] = e
	if err := cmd.Place(channel.HTTP, rt.pattern(cmd)); err != nil {
		return err
	}
	if e.raw {
		if len(cmd.Fields) > 0 {
			return fmt.Errorf("a rule needs the input %q, but a handler has no input: rules above it can only use headers and cookies", cmd.Fields[0].Name)
		}
		return nil
	}
	e.planReply(cmd)
	return errors.Join(e.planInput(cmd), s.sameSources(cmd, e))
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

// planInput decides where every input field comes from.
func (e *endpoint) planInput(cmd *gowuwu.Command) error {
	var errs []error
	fail := func(f string, a ...any) { errs = append(errs, fmt.Errorf(f, a...)) }
	e.source = map[string]param{}
	found := map[string]string{}
	for _, f := range cmd.Fields {
		id := fmt.Sprintf("%v.%s", cmd.In, f.Name)
		p := param{Field: f, name: f.Name}
		if kind, name, ok := channel.Tag(f.Tag, "http"); ok {
			p.from = kind
			if name != "" {
				p.name = name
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
			e.body = append(e.body, f)
		} else {
			if !f.Textual() {
				fail("%s (%v) can't be read from the %s: use a simple type or add `http:\"body\"`", id, f.Type, p.from)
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

func (s *server) handler() (_ http.Handler, err error) {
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
	for _, cmd := range s.app.Commands() {
		if e := s.endpoints[cmd]; e != nil {
			pattern := strings.TrimSpace(e.method + " " + e.path)
			routes = routes || !e.raw
			if !e.raw && strings.HasSuffix(pattern, "/") {
				pattern += "{$}" // a command answers only its own path
			}
			add(pattern, cmd.At, cmd.All[middleware](), e.handler(cmd))
		}
	}
	for _, m := range s.mounts {
		method, path, ok := strings.Cut(m.pattern, " ")
		if !ok {
			method, path = "", m.pattern
		}
		for _, p := range slices.Backward(m.at.All[prefix]()) {
			path = string(p) + path
		}
		add(strings.TrimSpace(method+" "+path), "Mount", m.at.All[middleware](), m.h)
	}
	if routes && !s.cfg.NoOpenAPI {
		pre, _ := s.app.Find[prefix]()
		add("GET "+string(pre)+s.cfg.OpenAPI, "OpenAPI", s.app.All[middleware](), http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			b, err := s.spec()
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
			problem(w, nil, &gowuwu.Error{Status: *miss.status,
				Code:    strings.ReplaceAll(strings.ToLower(http.StatusText(*miss.status)), " ", "_"),
				Message: strings.ToLower(http.StatusText(*miss.status))})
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
