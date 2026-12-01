// Package web is the HTTP channel.
package web

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/gowuwu/gowuwu"
	"github.com/gowuwu/gowuwu/internal/channel"
	"github.com/gowuwu/gowuwu/openapi"
)

type Config struct {
	Addr    string // default: ":8080"
	Title   string // of the OpenAPI document
	Version string
}

// Server is the channel. Pass it to gowuwu.New.
type Server struct {
	cfg     Config
	handler http.Handler
	spec    []byte
}

func New(cfg Config) *Server { return &Server{cfg: cfg} }

func (*Server) Name() string { return "http" }

// App is any app made by gowuwu.New.
type App interface {
	Channel(channel.Key, string) (gowuwu.Channel, error)
}

// Handler builds the app and returns its routes. It opens no port.
func Handler(app App) (http.Handler, error) {
	s, err := server(app)
	if err != nil {
		return nil, err
	}
	return s.handler, nil
}

// Spec builds the app and returns its OpenAPI document.
func Spec(app App) ([]byte, error) {
	s, err := server(app)
	if err != nil {
		return nil, err
	}
	return s.spec, nil
}

func server(app App) (*Server, error) {
	ch, err := app.Channel(channel.Key{}, "http")
	if err != nil {
		return nil, err
	}
	return ch.(*Server), nil
}

// Attach plans every command. The core calls it once, at the end of Build.
func (s *Server) Attach(_ channel.Key, b *gowuwu.Built) error {
	var errs []error
	var endpoints []*endpoint
	mux := http.NewServeMux()
	add := func(at, pattern string, h http.Handler) {
		defer func() { // net/http panics if two routes conflict
			if r := recover(); r != nil {
				errs = append(errs, fmt.Errorf("%s: %s: %s", at, pattern, position.ReplaceAllString(fmt.Sprint(r), "")))
			}
		}()
		if strings.HasSuffix(pattern, "/") {
			pattern += "{$}" // only its own path
		}
		mux.Handle(pattern, h)
	}
	for _, cmd := range b.Commands {
		e := &endpoint{cmd: cmd, method: cmd.Method("http"), path: cmd.Address("http")}
		if err := e.plan(); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", cmd.At, err))
		}
		endpoints = append(endpoints, e)
		add(cmd.At, e.method+" "+e.path, e)
	}
	if len(errs) == 0 {
		spec, err := json.Marshal(s.document(b, endpoints), json.Deterministic(true))
		if err != nil {
			return err
		}
		s.spec = spec
		add("OpenAPI", "GET /openapi.json", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(s.spec)
		}))
	}
	s.handler = mux
	return errors.Join(errs...)
}

var position = regexp.MustCompile(` \(registered at [^)]*\)`)

// Serve runs until ctx ends. Then it takes no new requests, and waits for the running ones.
func (s *Server) Serve(_ channel.Key, ctx context.Context) error {
	srv := &http.Server{Addr: s.cfg.Addr, Handler: s.handler, ReadHeaderTimeout: 5 * time.Second}
	if srv.Addr == "" {
		srv.Addr = ":8080"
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
	grace, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	return srv.Shutdown(grace)
}

// ---- one route

type endpoint struct {
	cmd          *gowuwu.Info
	method, path string
	params       []param
	body         []gowuwu.Field
	source       map[string]param // by field name. The body isn't here
	status       int
}

type param struct {
	gowuwu.Field
	from, name string // name is how the client writes it
}

var wildcard = regexp.MustCompile(`\{(\w+)(?:\.\.\.)?\}`)

// plan decides where every normal field comes from.
func (e *endpoint) plan() error {
	var errs []error
	e.source = map[string]param{}
	inPath := map[string]bool{}
	for _, w := range wildcard.FindAllStringSubmatch(e.path, -1) {
		inPath[w[1]] = true
	}
	used := map[string]bool{}
	view := e.cmd.For("http")
	for _, f := range view.Fields {
		if !f.Normal("http") {
			continue
		}
		from, name, _ := channel.Tag(f.Tag, "http")
		if name == "" {
			name = f.Name
		}
		switch {
		case from == "" && inPath[name]:
			from = "path"
		case from == "" && (e.method == "GET" || e.method == "DELETE"):
			from = "query"
		case from == "":
			from = "body"
		}
		if from == "path" && !inPath[name] {
			errs = append(errs, fmt.Errorf("%q comes from the path, but %s has no {%s}", f.Name, e.path, name))
		}
		if from == "path" {
			used[name] = true
		}
		if from == "body" {
			e.body = append(e.body, f)
			continue
		}
		if !f.Textual() {
			errs = append(errs, fmt.Errorf("%q (%v) can't come from the %s: use a simple type, or http:\"body\"", f.Name, f.Type, from))
		}
		p := param{f, from, name}
		e.params = append(e.params, p)
		e.source[f.Name] = p
	}
	for name := range inPath {
		if !used[name] {
			errs = append(errs, fmt.Errorf("%s has {%s}, but no input reads it", e.path, name))
		}
	}
	for _, x := range view.Errors {
		for _, f := range x.Body() {
			if slices.Contains(reserved, f.Name) {
				errs = append(errs, fmt.Errorf("the error %s has a field %q, which is already in every error: rename it", x.Code, f.Name))
			}
		}
	}
	out := e.cmd.Output()
	switch {
	case out.Statuses != nil:
		e.status = out.Statuses[0]
	case out.Result == nil:
		e.status = http.StatusNoContent
	default:
		e.status = http.StatusOK
	}
	return errors.Join(errs...)
}

const maxBody = 1 << 20

func (e *endpoint) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var body func(string) (channel.Raw, bool, error)
	query := r.URL.Query()
	out, err := e.cmd.Run(channel.Key{}, r.Context(), "http", channel.Request{
		Outside: func(kind, name string) ([]string, bool) {
			if kind == "header" {
				v := r.Header.Values(name)
				return v, len(v) > 0
			}
			if c, err := r.Cookie(name); err == nil && kind == "cookie" {
				return []string{c.Value}, true
			}
			return nil, false
		},
		Read: func(field string) (channel.Raw, bool, error) {
			p, ok := e.source[field]
			switch {
			case ok && p.from == "path":
				return channel.Raw{Text: []string{r.PathValue(p.name)}}, true, nil
			case ok:
				return channel.Raw{Text: query[p.name]}, query[p.name] != nil, nil
			case body == nil: // read only now, so 401 doesn't need it
				var err error
				if body, err = readBody(w, r, e.body); err != nil {
					return channel.Raw{}, false, err
				}
			}
			return body(field)
		},
	})
	if err == nil {
		err = e.reply(w, out)
	}
	if err != nil {
		writeError(w, err)
	}
}

func readBody(w http.ResponseWriter, r *http.Request, fields []gowuwu.Field) (func(string) (channel.Raw, bool, error), error) {
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	if _, large := errors.AsType[*http.MaxBytesError](err); large {
		return nil, &httpError{http.StatusRequestEntityTooLarge, "body_too_large", "the body is too large"}
	}
	if err != nil {
		return nil, &httpError{http.StatusBadRequest, "invalid_body", "the body can't be read"}
	}
	if kind := r.Header.Get("Content-Type"); kind != "" {
		if kind, _, _ = mime.ParseMediaType(kind); kind != "application/json" && !strings.HasSuffix(kind, "+json") {
			return nil, &httpError{http.StatusUnsupportedMediaType, "unsupported_body", "send JSON"}
		}
	}
	return gowuwu.ReadJSON(channel.Key{}, data, fields)
}

func (e *endpoint) reply(w http.ResponseWriter, out any) error {
	info := e.cmd.Output()
	status := e.status
	if n := info.Status(out); n != 0 {
		status = n
	}
	if info.Statuses != nil && !slices.Contains(info.Statuses, status) {
		slog.Error("the status isn't in the tag of the output", "command", e.cmd.String(), "status", status)
		return gowuwu.Internal
	}
	var body []byte
	if info.Result != nil {
		result := info.Of(out)
		if raw, ok := result.([]byte); ok && slices.ContainsFunc(info.Headers, isContentType) {
			body = raw
		} else {
			var err error
			if body, err = json.Marshal(result); err != nil { // before the status
				slog.Error("the output can't be JSON", "command", e.cmd.String(), "error", err)
				return gowuwu.Internal
			}
			w.Header().Set("Content-Type", "application/json")
		}
	}
	for _, f := range info.Headers {
		v := info.Value(out, f)
		if c, ok := v.Interface().(http.Cookie); ok {
			http.SetCookie(w, &c)
			continue
		}
		text := fmt.Sprint(v.Interface())
		if v.IsZero() {
			text = f.Tag.Get("default")
		}
		if text != "" {
			w.Header().Set(f.Name, text)
		}
	}
	w.WriteHeader(status)
	_, _ = w.Write(body)
	return nil
}

func isContentType(f gowuwu.Field) bool { return strings.EqualFold(f.Name, "Content-Type") }

// ---- errors

// statuses is the only place with the HTTP status of a category.
var statuses = map[gowuwu.Category]int{
	gowuwu.CategoryInvalid:         400,
	gowuwu.CategoryUnauthenticated: 401,
	gowuwu.CategoryForbidden:       403,
	gowuwu.CategoryNotFound:        404,
	gowuwu.CategoryConflict:        409,
	gowuwu.CategoryLimited:         429,
	gowuwu.CategoryInternal:        500,
	gowuwu.CategoryUnavailable:     503,
	gowuwu.CategoryTimeout:         504,
}

func statusOf(e *gowuwu.Error) int {
	if kind, value, _ := channel.Tag(e.Tag, "http"); kind == "status" {
		var n int
		_, _ = fmt.Sscan(value, &n) // the core has already checked it
		return n
	}
	return statuses[e.Category]
}

// httpError exists only on HTTP.
type httpError struct {
	status        int
	code, message string
}

func (e *httpError) Error() string { return e.message }

// problem is application/problem+json (RFC 9457).
type problem struct {
	Title  string              `json:"title"`
	Status int                 `json:"status"`
	Code   string              `json:"code"`
	Detail string              `json:"detail"`
	Errors []gowuwu.FieldError `json:"errors,omitempty"`
}

// reserved are the names that an error with data can't use.
var reserved = []string{"type", "title", "status", "code", "detail", "errors", "instance"}

func writeError(w http.ResponseWriter, err error) {
	p := problem{Status: 500, Code: gowuwu.Internal.Code, Detail: gowuwu.Internal.Message}
	e, public := errors.AsType[*gowuwu.Error](err)
	if x, ok := errors.AsType[*httpError](err); ok {
		p.Status, p.Code, p.Detail = x.status, x.code, x.message
	} else if public {
		p.Status, p.Code, p.Detail, p.Errors = statusOf(e), e.Code, e.Message, e.Fields
	}
	p.Title = http.StatusText(p.Status)
	b, _ := json.Marshal(p)
	if public && len(e.Body()) > 0 {
		var buf bytes.Buffer
		enc := jsontext.NewEncoder(&buf)
		if enc.WriteToken(jsontext.BeginObject) == nil && e.WriteBody(enc) == nil && enc.WriteToken(jsontext.EndObject) == nil {
			data := bytes.TrimSpace(buf.Bytes())
			b = slices.Concat(b[:len(b)-1], []byte(","), data[1:])
		}
	}
	if public {
		for _, f := range e.Headers() {
			_, name, _ := channel.Tag(f.Tag, "http")
			w.Header().Set(name, fmt.Sprint(e.Value(f).Interface()))
		}
	}
	w.Header().Set("Content-Type", "application/problem+json")
	w.WriteHeader(p.Status)
	_, _ = w.Write(b)
}

// ---- OpenAPI

func (s *Server) document(b *gowuwu.Built, endpoints []*endpoint) *openapi.Document {
	schemas := b.Schemas("#/components/schemas/")
	doc := &openapi.Document{
		OpenAPI: "3.1.0",
		Info:    openapi.Info{Title: s.cfg.Title, Version: s.cfg.Version},
		Paths:   map[string]map[string]*openapi.Operation{},
	}
	for _, e := range endpoints {
		if doc.Paths[e.path] == nil {
			doc.Paths[e.path] = map[string]*openapi.Operation{}
		}
		doc.Paths[e.path][strings.ToLower(e.method)] = e.operation(schemas)
	}
	doc.Components.Schemas = schemas.Named()
	b.EditOpenAPI(doc)
	return doc
}

func (e *endpoint) operation(s *gowuwu.Schemas) *openapi.Operation {
	op := &openapi.Operation{Summary: e.cmd.Doc.Summary, Description: e.cmd.Doc.Description, Responses: map[string]*openapi.Response{}}
	for _, p := range e.params {
		op.Parameters = append(op.Parameters, openapi.Parameter{Name: p.name, In: p.from, Required: p.Required || p.from == "path", Schema: s.Field(p.Field)})
	}
	view := e.cmd.For("http")
	for _, o := range view.Outside {
		if o.Channel == "http" {
			op.Parameters = append(op.Parameters, openapi.Parameter{Name: o.Name, In: o.Kind, Required: o.Field.Required, Schema: s.Field(o.Field)})
		}
	}
	errs := slices.Clone(view.Errors)
	if len(view.Fields)+len(view.Outside) > 0 {
		errs = append(errs, &gowuwu.Error{Category: gowuwu.CategoryInvalid, Code: "invalid_input", Message: "the input is not valid"})
	}
	if len(e.body) > 0 {
		required := slices.ContainsFunc(e.body, func(f gowuwu.Field) bool { return f.Required })
		op.RequestBody = &openapi.Body{Required: required, Content: map[string]openapi.Media{"application/json": {Schema: s.Object(e.body)}}}
	}

	out := e.cmd.Output()
	ok := out.Statuses
	if ok == nil {
		ok = []int{e.status}
	}
	for _, status := range ok {
		r := &openapi.Response{Description: http.StatusText(status)}
		if out.Result != nil {
			r.Content = map[string]openapi.Media{"application/json": {Schema: s.Type(out.Result)}}
		}
		for _, f := range out.Headers {
			if r.Headers == nil {
				r.Headers = map[string]openapi.Header{}
			}
			r.Headers[f.Name] = openapi.Header{Schema: &openapi.Schema{Type: "string"}}
			if d := f.Tag.Get("default"); out.Result == reflect.TypeFor[[]byte]() && isContentType(f) && d != "" {
				r.Content = map[string]openapi.Media{d: {Schema: &openapi.Schema{}}}
			}
		}
		op.Responses[fmt.Sprint(status)] = r
	}
	e.errors(op, s, append(errs, gowuwu.Internal))
	return op
}

// errors adds one reply for each status, with the exact codes.
func (e *endpoint) errors(op *openapi.Operation, s *gowuwu.Schemas, errs []*gowuwu.Error) {
	byStatus := map[int][]*gowuwu.Error{}
	for _, x := range errs {
		byStatus[statusOf(x)] = append(byStatus[statusOf(x)], x)
	}
	for status, errs := range byStatus {
		r := &openapi.Response{Description: http.StatusText(status)}
		var plain []string
		var all []*openapi.Schema
		for _, x := range errs {
			for _, f := range x.Headers() {
				_, name, _ := channel.Tag(f.Tag, "http")
				if r.Headers == nil {
					r.Headers = map[string]openapi.Header{}
				}
				r.Headers[name] = openapi.Header{Schema: s.Type(f.Type)}
			}
			if len(x.Body()) == 0 {
				plain = append(plain, x.Code)
				continue
			}
			o := problemSchema([]string{x.Code})
			for _, f := range x.Body() {
				o.Properties[f.Name] = s.Type(f.Type)
				o.Required = append(o.Required, f.Name)
			}
			all = append(all, o)
		}
		if plain != nil {
			all = append(all, problemSchema(plain))
		}
		schema := all[0]
		if len(all) > 1 {
			schema = &openapi.Schema{OneOf: all}
		}
		r.Content = map[string]openapi.Media{"application/problem+json": {Schema: schema}}
		op.Responses[fmt.Sprint(status)] = r
	}
}

func problemSchema(codes []string) *openapi.Schema {
	text := func() *openapi.Schema { return &openapi.Schema{Type: "string"} }
	o := &openapi.Schema{Type: "object", Required: []string{"title", "status", "code", "detail"}, Properties: map[string]*openapi.Schema{
		"title": text(), "status": {Type: "integer"}, "code": {Type: "string", Enum: codes}, "detail": text(),
	}}
	if slices.Contains(codes, "invalid_input") {
		o.Properties["errors"] = &openapi.Schema{Type: "array", Items: &openapi.Schema{Type: "object",
			Properties: map[string]*openapi.Schema{"field": text(), "message": text()}, Required: []string{"field", "message"}}}
	}
	return o
}
