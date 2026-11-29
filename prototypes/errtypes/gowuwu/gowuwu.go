package gowuwu

import (
	"context"
	"encoding"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"reflect"
	"runtime"
	"strconv"
	"strings"
)

type Ctx[In any] struct {
	context.Context
	In In
}

type NoOutput *struct{}

type Error struct {
	status int
	title  string
}

func NewError(status int, title string) *Error { return &Error{status: status, title: title} }
func (e *Error) Error() string                 { return e.title }
func (e *Error) Status() int                   { return e.status }

var (
	ErrInvalid  = NewError(http.StatusBadRequest, "invalid input")
	errInternal = NewError(http.StatusInternalServerError, "internal error")
)

type Errorer interface{ Errors() []error }

var registry = map[reflect.Type][]error{}

func Errors[T any](errs ...error) struct{} {
	t := reflect.TypeFor[T]()
	registry[t] = append(registry[t], errs...)
	return struct{}{}
}

var (
	errorType     = reflect.TypeFor[error]()
	errorerType   = reflect.TypeFor[Errorer]()
	noOutputType  = reflect.TypeFor[NoOutput]()
	textMarshaler = reflect.TypeFor[encoding.TextMarshaler]()
)

type App struct {
	title, version string
	routes         []*Route
}

type Route struct {
	method, path, name string
	status             int
	fn                 reflect.Value
	ctx, in, out       reflect.Type
	errs               []error
}

func New(title, version string) *App { return &App{title: title, version: version} }

func (a *App) Get(path string, fn any) *Route    { return a.add(http.MethodGet, path, fn) }
func (a *App) Post(path string, fn any) *Route   { return a.add(http.MethodPost, path, fn) }
func (a *App) Put(path string, fn any) *Route    { return a.add(http.MethodPut, path, fn) }
func (a *App) Delete(path string, fn any) *Route { return a.add(http.MethodDelete, path, fn) }

func (r *Route) Status(code int) *Route { r.status = code; return r }

func (a *App) add(method, path string, fn any) *Route {
	v := reflect.ValueOf(fn)
	t := v.Type()
	if t.Kind() != reflect.Func || t.NumIn() != 1 || t.NumOut() != 2 || t.Out(1) != errorType || t.In(0).Kind() != reflect.Pointer {
		panic(fmt.Sprintf("gowuwu: %s %s: a command is func(*gowuwu.Ctx[In]) (Out, error)", method, path))
	}
	ctx := t.In(0).Elem()
	in, ok := ctx.FieldByName("In")
	if !ok {
		panic(fmt.Sprintf("gowuwu: %s %s: the context has no In field", method, path))
	}
	r := &Route{method: method, path: path, name: commandName(v), status: http.StatusOK, fn: v, ctx: ctx, in: in.Type, out: t.Out(0)}
	a.routes = append(a.routes, r)
	return r
}

func commandName(v reflect.Value) string {
	full := runtime.FuncForPC(v.Pointer()).Name()
	full = strings.TrimSuffix(full[strings.LastIndex(full, "/")+1:], "-fm")
	parts := strings.Split(full, ".")
	if len(parts) != 3 {
		panic("gowuwu: a command must be a method: " + full)
	}
	return strings.ToLower(strings.Trim(parts[1], "(*)")) + "." + strings.ToLower(parts[2])
}

func (a *App) build() {
	for _, r := range a.routes {
		var errs []error
		if len(fields(r.in)) > 0 {
			errs = append(errs, ErrInvalid)
		}
		errs = append(errs, collectErrors(r.in, r.out)...)
		r.errs = dedupe(append(errs, errInternal))
	}
}

func (a *App) Handler() http.Handler {
	spec, err := a.Spec()
	if err != nil {
		panic(err)
	}
	mux := http.NewServeMux()
	for _, r := range a.routes {
		mux.HandleFunc(r.method+" "+r.path, r.serve)
	}
	mux.HandleFunc("GET /openapi.json", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write(spec)
	})
	return mux
}

func (rt *Route) serve(w http.ResponseWriter, r *http.Request) {
	in := reflect.New(rt.in).Elem()
	if rt.method == http.MethodPost || rt.method == http.MethodPut {
		dec := json.NewDecoder(r.Body)
		dec.DisallowUnknownFields()
		if err := dec.Decode(in.Addr().Interface()); err != nil {
			writeError(w, ErrInvalid)
			return
		}
	}
	params := pathParams(rt.path)
	query := r.URL.Query()
	for _, f := range fields(rt.in) {
		fv := in.FieldByIndex(f.index)
		switch {
		case contains(params, f.name):
			if err := setString(fv, r.PathValue(f.name)); err != nil {
				writeError(w, ErrInvalid)
				return
			}
		case (rt.method == http.MethodGet || rt.method == http.MethodDelete) && query.Has(f.name):
			if err := setString(fv, query.Get(f.name)); err != nil {
				writeError(w, ErrInvalid)
				return
			}
		}
	}
	if !valid(in) {
		writeError(w, ErrInvalid)
		return
	}
	c := reflect.New(rt.ctx)
	c.Elem().FieldByName("Context").Set(reflect.ValueOf(r.Context()))
	c.Elem().FieldByName("In").Set(in)
	res := rt.fn.Call([]reflect.Value{c})
	if e := res[1].Interface(); e != nil {
		writeError(w, e.(error))
		return
	}
	if rt.out == noOutputType {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(rt.status)
	json.NewEncoder(w).Encode(res[0].Interface())
}

func statusOf(err error) int {
	var s interface{ Status() int }
	if errors.As(err, &s) {
		return s.Status()
	}
	return http.StatusInternalServerError
}

func writeError(w http.ResponseWriter, err error) {
	status := statusOf(err)
	body := map[string]any{}
	if status == http.StatusInternalServerError {
		err = errInternal
	} else if reflect.TypeOf(err).Kind() == reflect.Struct {
		b, _ := json.Marshal(err)
		var extra map[string]any
		json.Unmarshal(b, &extra)
		maps.Copy(body, extra)
	}
	body["type"] = "about:blank"
	body["title"] = err.Error()
	body["status"] = status
	w.Header().Set("Content-Type", "application/problem+json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(body)
}

type field struct {
	name     string
	index    []int
	typ      reflect.Type
	required bool
	max      int
}

func fields(t reflect.Type) []field {
	if t.Kind() != reflect.Struct {
		return nil
	}
	var out []field
	for i := range t.NumField() {
		sf := t.Field(i)
		if !sf.IsExported() {
			continue
		}
		if sf.Anonymous && sf.Type.Kind() == reflect.Struct && !isText(sf.Type) {
			for _, f := range fields(sf.Type) {
				f.index = append([]int{i}, f.index...)
				out = append(out, f)
			}
			continue
		}
		name := sf.Name
		if tag := strings.Split(sf.Tag.Get("json"), ",")[0]; tag == "-" {
			continue
		} else if tag != "" {
			name = tag
		}
		f := field{name: name, index: []int{i}, typ: sf.Type}
		for _, rule := range strings.Split(sf.Tag.Get("validate"), ",") {
			if rule == "required" {
				f.required = true
			}
			if n, ok := strings.CutPrefix(rule, "max="); ok {
				f.max, _ = strconv.Atoi(n)
			}
		}
		out = append(out, f)
	}
	return out
}

func valid(v reflect.Value) bool {
	for _, f := range fields(v.Type()) {
		fv := v.FieldByIndex(f.index)
		if f.required && fv.IsZero() {
			return false
		}
		if f.max > 0 && fv.Kind() == reflect.String && len(fv.String()) > f.max {
			return false
		}
	}
	return true
}

func setString(v reflect.Value, s string) error {
	if v.Kind() == reflect.Pointer {
		nv := reflect.New(v.Type().Elem())
		if err := setString(nv.Elem(), s); err != nil {
			return err
		}
		v.Set(nv)
		return nil
	}
	if u, ok := v.Addr().Interface().(encoding.TextUnmarshaler); ok {
		return u.UnmarshalText([]byte(s))
	}
	switch v.Kind() {
	case reflect.String:
		v.SetString(s)
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		n, err := strconv.ParseInt(s, 10, 64)
		if err != nil {
			return err
		}
		v.SetInt(n)
	case reflect.Bool:
		b, err := strconv.ParseBool(s)
		if err != nil {
			return err
		}
		v.SetBool(b)
	default:
		return fmt.Errorf("gowuwu: unsupported parameter type %s", v.Type())
	}
	return nil
}

func isText(t reflect.Type) bool {
	return t.Implements(textMarshaler) || reflect.PointerTo(t).Implements(textMarshaler)
}

func pathParams(path string) []string {
	var out []string
	for _, seg := range strings.Split(path, "/") {
		if name, ok := strings.CutPrefix(seg, "{"); ok {
			out = append(out, strings.TrimSuffix(name, "}"))
		}
	}
	return out
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}
