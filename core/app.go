// Package core takes commands and connects them to channels.
//
// A chain describes what comes next. Command or Branch closes it:
//
//	create := app.HTTP("POST /todos").CLI("todo create").Command(todo.Create)
//	admin := app.HTTP("/admin").CLI("admin").WithAuth().Branch()
package core

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/go-origo/origo/internal/channel"
	"github.com/go-origo/origo/internal/observe"
	"github.com/go-origo/origo/openapi"
)

type (
	// NoInput is for functions without an input.
	NoInput struct{}
	// NoOutput is for commands without an output.
	NoOutput struct{}
	// Next runs the rest of the chain with the middleware context or a context derived from it.
	Next = func(context.Context) error
	// Schema describes a type.
	Schema = openapi.Schema
)

// Doc describes a command.
type Doc struct {
	Summary, Description string
	// OperationID names the command in OpenAPI. Empty, it is the package and name of the
	// function, such as "orders.List", unless two routes would share it.
	OperationID string
	// Tags group the command in OpenAPI, where client generators split code by tag. Empty,
	// the tag is the package of the function, such as "orders".
	Tags []string
}

func (d Doc) isZero() bool {
	return d.Summary == "" && d.Description == "" && d.OperationID == "" && len(d.Tags) == 0
}

// Channel is HTTP, CLI or MCP. Only origo can write one.
type Channel interface {
	Name() string
	Attach(channel.Key, *Built) error
}

// Core is embedded by the user's App.
type Core[S any] struct{ Ext[S] }

// App is what an extension gets in Setup. Use it as it is if you need no extensions.
type App struct{ Core[App] }

// Ext is embedded by extensions. S is the user's App. An exported method that returns *S is
// part of the chain:
//
//	func (a *Auth[S]) WithAuth() *S { return a.With(...) }
//
// An extension can have Setup(*core.App) error. New calls it once. Hooks that Setup adds with
// app.Before or app.With and leaves without a Command or Branch run on every command, before
// the app's own and in the order the App embeds its extensions. origo check takes such a chain
// for a forgotten one, so put //origo:ignore unclosed above it.
//
// The chain copies extensions by value in spawn. Keep locks and other
// state that cannot be copied behind pointers.
type Ext[S any] struct {
	self *S
	n    *node
}

// Setup gives Core precedence over extension methods named Setup.
func (*Core[S]) Setup(*App) error { return nil }

type shared struct {
	// values is set once by newApp and only read afterwards, so it needs no lock.
	values       map[any]any
	observers    []observe.Observer // from values, nil in most apps
	channels     []Channel
	channelNames map[string]Channel
	nodes        []*node
	setupNodes   int // how many of nodes the extensions' and modules' Setup made
	branches     []*node
	cmds         []*Info
	subs         []*Subscription
	listeners    []*pendingListener
	events       *Events
	resolvers    map[resolverKey]*resolver
	resolverList []*resolver
	rules        map[string]map[reflect.Type]customRule
	types        map[reflect.Type]registeredType
	kinds        map[Category]ErrKind // user-defined kinds by name, so each has one definition
	onBuild      []func(*Info) error
	openapi      []func(*openapi.Document)
	skip         []string // extension method prefixes excluded from caller()
	errs         []error
	buildOnce    sync.Once
	frozen       atomic.Bool
	done         atomic.Bool
	setupDepth   int
	buildErr     error
	stopping     atomic.Pointer[context.Context] // Exec's serving context, canceled when shutdown starts
}

type node struct {
	*shared
	parent      *node
	at          string
	middlewares []*middleware
	address     map[string]string
	events      []EventSpec
	queued      EventSpec // the event of ONQUEUED, whose job name is address["queue"]
	meta        map[any]any
	doc         Doc
	chain       bool
	closed      bool
	reused      bool
}

func init() {
	channel.NewApp = func(self any, channels []any, values map[any]any, events any, setup func(app any) error) bool {
		chs := make([]Channel, len(channels))
		for i, ch := range channels {
			chs[i], _ = ch.(Channel)
		}
		dispatcher, _ := events.(*Events)
		return newApp(self, chs, values, dispatcher, setup)
	}
}

// coreMarker finds Core[S] among the fields without knowing S.
type coreMarker interface {
	appTypes() (app, ext reflect.Type)
}

func (*Core[S]) appTypes() (app, ext reflect.Type) {
	return reflect.TypeFor[S](), reflect.TypeFor[Ext[S]]()
}

// newApp configures *S and its channels. S must be a struct that embeds Core[S] by
// value; for any other S, newApp reports false. Applications reach it through
// origo.New or origo.Run, which build the channels from one origo.Config.
func newApp(self any, channels []Channel, values map[any]any, events *Events, setup func(app any) error) bool {
	s := &shared{
		values:       values,
		channelNames: map[string]Channel{},
		resolvers:    map[resolverKey]*resolver{},
		rules:        map[string]map[reflect.Type]customRule{},
		types:        map[reflect.Type]registeredType{},
	}
	s.observers, _ = values[observe.Key{}].([]observe.Observer)
	if events == nil {
		events = &Events{}
	}
	s.events = events
	events.s = s
	n := &node{shared: s}
	t := reflect.TypeOf(self).Elem()
	if t.Kind() != reflect.Struct {
		return false
	}
	var coreType, extType reflect.Type
	for f := range t.Fields() {
		if !f.Anonymous || !f.IsExported() || f.Type.Kind() != reflect.Struct {
			continue
		}
		if m, ok := reflect.New(f.Type).Interface().(coreMarker); ok && f.Type.PkgPath() == reflect.TypeFor[App]().PkgPath() {
			if app, ext := m.appTypes(); app == t {
				coreType, extType = f.Type, ext
			}
		}
	}
	for i := range t.NumField() {
		f := t.Field(i)
		switch {
		case !f.IsExported():
			n.fail("%v.%s must be exported", t, f.Name)
		case f.Type.Kind() == reflect.Pointer:
			n.fail("%v.%s: embed by value", t, f.Name)
		case !reflect.PointerTo(f.Type).Implements(reflect.TypeFor[binder]()):
			n.fail("%v.%s must be core.Core or an extension", t, f.Name)
		default:
			name, _, _ := strings.Cut(f.Type.Name(), "[")
			prefix := f.Type.PkgPath() + "."
			n.skip = append(n.skip, prefix+"(*"+name+"[", prefix+"(*"+name+").",
				prefix+name+"[", prefix+name+".", prefix+name+").")
			if path := copyLockPath(f.Type, coreType, extType); path != "" {
				n.fail("%v.%s contains %s by value: keep locks and non-copyable state behind pointers", t, f.Name, path)
			}
		}
	}
	if coreType == nil {
		n.fail("%v must anonymously embed core.Core[%v]", t, t)
	}
	for _, ch := range channels {
		if isNil(ch) {
			n.fail("New: channel is nil")
			continue
		}
		name := ch.Name()
		if _, exists := n.channelNames[name]; exists {
			n.fail("New: channel %q is registered twice", name)
			continue
		}
		n.channelNames[name] = ch
		n.channels = append(n.channels, ch)
	}
	fields := reflect.ValueOf(self).Elem()
	if err := bindFields(fields, self, n); err != nil {
		return true
	}
	n.setupDepth++
	defer func() { n.setupDepth-- }()
	for i := range fields.NumField() {
		field := t.Field(i)
		if !canBind(field) || field.Type == coreType {
			continue
		}
		if ext, ok := fields.Field(i).Addr().Interface().(interface{ Setup(*App) error }); ok {
			if err := ext.Setup(spawn(App{}, n)); err != nil {
				n.fail("%v Setup: %w", field.Type, err)
			}
		}
	}
	if setup != nil {
		if err := setup(spawn(App{}, n)); err != nil {
			s.errs = append(s.errs, err)
		}
	}
	s.setupNodes = len(s.nodes)
	return true
}

func copyLockPath(t, coreType, extType reflect.Type) string {
	for t.Kind() == reflect.Array {
		t = t.Elem()
	}
	if t.Kind() != reflect.Struct || t == coreType || t == extType {
		return ""
	}
	if t.PkgPath() == "sync" {
		switch t.Name() {
		case "Once", "WaitGroup", "Map", "Cond", "Pool":
			return t.String()
		}
	}
	locker := reflect.TypeFor[sync.Locker]()
	if t.PkgPath() == "sync/atomic" || reflect.PointerTo(t).Implements(locker) && !t.Implements(locker) {
		return t.String()
	}
	for i := range t.NumField() {
		f := t.Field(i)
		if path := copyLockPath(f.Type, coreType, extType); path != "" {
			return f.Name + " (" + path + ")"
		}
	}
	return ""
}

func isNil(value any) bool {
	if value == nil {
		return true
	}
	v := reflect.ValueOf(value)
	switch v.Kind() {
	case reflect.Chan, reflect.Func, reflect.Map, reflect.Pointer, reflect.Slice:
		return v.IsNil()
	default:
		return false
	}
}

type binder interface{ bind(any, *node) error }

func (e *Ext[S]) bind(self any, n *node) error {
	if e == nil {
		return errors.New("must embed by value")
	}
	s, ok := self.(*S)
	if !ok {
		return fmt.Errorf("is made for %v: write [%s]", reflect.TypeFor[S](), reflect.TypeOf(self).Elem().Name())
	}
	e.self, e.n = s, n
	return nil
}

// spawn shows a node with the user's methods. It copies the configs of the extensions, so
// what they change later must be behind a pointer.
func spawn[S any](app S, n *node) *S {
	self := &app
	_ = bindFields(reflect.ValueOf(self).Elem(), self, n)
	return self
}

func canBind(field reflect.StructField) bool {
	return field.IsExported() && field.Type.Kind() == reflect.Struct &&
		reflect.PointerTo(field.Type).Implements(reflect.TypeFor[binder]())
}

func bindFields(fields reflect.Value, self any, n *node) error {
	var errs []error
	t := fields.Type()
	for i := range fields.NumField() {
		f := t.Field(i)
		if !canBind(f) {
			continue
		}
		if err := fields.Field(i).Addr().Interface().(binder).bind(self, n); err != nil {
			n.fail("%v.%s %w", fields.Type(), f.Name, err)
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (n *node) fail(format string, args ...any) {
	n.errs = append(n.errs, fmt.Errorf("%s: %w", n.caller(), fmt.Errorf(format, args...)))
}

func (s *shared) caller() string {
	pcs := make([]uintptr, 32)
	frames := runtime.CallersFrames(pcs[:runtime.Callers(2, pcs)])
	for {
		f, more := frames.Next()
		// The test-only New lives in a _test.go file but is not the caller.
		testFile := strings.HasSuffix(f.File, "_test.go") && !strings.HasPrefix(f.Function, pkgPath+".New[")
		if !s.isInsideFrame(f.Function) || testFile || !more {
			return fmt.Sprintf("%s:%d", filepath.Base(f.File), f.Line)
		}
	}
}

func (s *shared) isInsideFrame(fn string) bool {
	if strings.HasPrefix(fn, "reflect.") ||
		strings.HasPrefix(fn, "iter.") ||
		strings.HasPrefix(fn, "runtime.") ||
		strings.HasPrefix(fn, pkgPath+".") ||
		strings.HasPrefix(fn, modPath+".") ||
		strings.HasPrefix(fn, modPath+"/internal/") ||
		strings.HasPrefix(fn, modPath+"/web.") ||
		strings.HasPrefix(fn, modPath+"/cli.") ||
		strings.HasPrefix(fn, modPath+"/mcp.") ||
		strings.HasPrefix(fn, modPath+"/openapi.") ||
		strings.HasPrefix(fn, modPath+"/cron.") ||
		strings.HasPrefix(fn, modPath+"/ws.") ||
		strings.HasPrefix(fn, modPath+"/grpc.") ||
		strings.HasPrefix(fn, modPath+"/queue.") ||
		strings.HasPrefix(fn, modPath+"/testing.") {
		return true
	}
	return slices.ContainsFunc(s.skip, func(p string) bool { return strings.HasPrefix(fn, p) })
}

func (e *Ext[S]) change() *node {
	if e.n == nil {
		panic("origo: this app was not made by New")
	}
	if e.n.frozen.Load() {
		panic("origo: " + e.n.caller() + ": the app is already built, so it can't change")
	}
	return e.n
}

func (e *Ext[S]) open() *Ext[S] {
	n := e.change()
	if n.chain {
		if n.closed && !n.reused {
			n.reused = true
			n.fail("the chain of %s is already closed: save a Branch() to use it more than once", n.at)
		}
		return e
	}
	c := &node{shared: n.shared, parent: n, at: n.caller(), address: map[string]string{}, chain: true}
	n.nodes = append(n.nodes, c)
	x := &Ext[S]{n: c}
	x.self = spawn(*e.self, c)
	return x
}

func (e *Ext[S]) connect(ch, address string, opts []setting) *S {
	x := e.open()
	if x.n.closed {
		return x.self
	}
	if _, ok := x.n.address[ch]; ok {
		x.n.fail("%s is already in this chain", x.n.trigger(ch))
		return x.self
	}
	x.n.address[ch] = address
	for i, o := range opts {
		if o.key == nil {
			x.n.fail("%s option %d is empty: make it with the channel package", x.n.trigger(ch), i)
			continue
		}
		if x.n.meta == nil {
			x.n.meta = map[any]any{}
		}
		x.n.meta[o.key] = o.value
	}
	return x.self
}

// trigger names the method that gave the chain its address on ch.
func (n *node) trigger(ch string) string {
	if ch == "queue" && n.queued != nil {
		return "ONQUEUED"
	}
	return strings.ToUpper(ch)
}

// HTTP is a method and a path, as in net/http: "POST /todos". Before Branch it is a prefix,
// such as "/admin". Options from package web, such as web.MaxBody, configure the route; before
// Branch they apply to every command in the branch.
func (e *Ext[S]) HTTP(pattern string, opts ...HTTPOption) *S {
	return e.connect("http", pattern, settings(opts))
}

// CLI is a name such as "todo create". Before Branch it is a prefix. Options from package cli,
// such as cli.Confirm, configure the command; before Branch they apply to every command in it.
func (e *Ext[S]) CLI(name string, opts ...CLIOption) *S {
	return e.connect("cli", name, settings(opts))
}

// MCP is the name of a tool, such as "todo_create". Before Branch it is a prefix. Options from
// package mcp, such as mcp.Annotations, configure the tool; before Branch they apply to every tool.
func (e *Ext[S]) MCP(name string, opts ...MCPOption) *S {
	return e.connect("mcp", name, settings(opts))
}

// CRON sets the schedule expression for a cron job, such as "@every 1m". Options from package
// cron, such as cron.Overlap, configure the job.
func (e *Ext[S]) CRON(spec string, opts ...CronOption) *S {
	return e.connect("cron", spec, settings(opts))
}

// WS is a WebSocket method name, such as "todo.create". Before Branch it is a prefix joined with ".".
func (e *Ext[S]) WS(name string) *S { return e.connect("ws", name, nil) }

// Connect sets the address or prefix of a channel that lives outside this module, for the
// extension of its package: queue.Queue adds QUEUE with it, and grpc.Services adds GRPC.
func (e *Ext[S]) Connect(_ channel.Key, ch, address string, opts ...ChannelOption) *S {
	return e.connect(ch, address, settings(opts))
}

// Doc describes the command.
func (e *Ext[S]) Doc(d Doc) *S {
	x := e.open()
	if x.n.closed {
		return x.self
	}
	for i, tag := range d.Tags {
		if strings.TrimSpace(tag) == "" {
			x.n.fail("Doc tag %d is empty", i)
		} else if slices.Contains(d.Tags[:i], tag) {
			x.n.fail("Doc tag %q is repeated", tag)
		}
	}
	// The caller keeps the slice; a later change to it must not reach the built command.
	d.Tags = slices.Clone(d.Tags)
	x.n.doc = d
	return x.self
}

// Set attaches metadata to the chain, inherited by commands in a branch. Extensions use it with OnBuild.
func (e *Ext[S]) Set(key, value any) *S {
	x := e.open()
	if x.n.closed {
		return x.self
	}
	if key == nil || !reflect.TypeOf(key).Comparable() || !reflect.ValueOf(key).Comparable() {
		x.n.fail("Set needs a non-nil, comparable key")
		return x.self
	}
	if x.n.meta == nil {
		x.n.meta = map[any]any{}
	}
	x.n.meta[key] = value
	return x.self
}

// Chain is for the methods of extensions that add more than one thing. In an extension, *S
// has no methods, because Go doesn't know what S is there.
func (e *Ext[S]) Chain(f func(chain *App)) *S {
	x := e.open()
	if x.n.closed {
		return x.self
	}
	if f == nil {
		x.n.fail("Chain callback is nil")
		return x.self
	}
	x.n.setupDepth++
	defer func() { x.n.setupDepth-- }()
	f(spawn(App{}, x.n))
	if x.n.closed {
		x.n.fail("Chain can't close the chain: the user does it, with Command or Branch")
	}
	return x.self
}

// Branch closes the chain. The branch has its middleware, and its addresses as prefixes.
func (e *Ext[S]) Branch() *S {
	x := e.open()
	if x.n.closed {
		return x.self
	}
	x.n.closed = true
	x.n.checkQueuedON("name") // the address is a prefix, not a job name
	for ch, a := range x.n.address {
		if ch == "queue" && x.n.queued != nil {
			x.n.fail("ONQUEUED cannot be used before Branch: write it on each command")
			continue
		}
		if ch == "cron" {
			x.n.fail("CRON cannot be used as a Branch prefix")
			continue
		}
		if !matchPrefix(ch, a) {
			x.n.fail("%s(%q) isn't a prefix such as %s", strings.ToUpper(ch), a, examples[ch])
		}
	}
	if !x.n.doc.isZero() {
		x.n.fail("Doc is only for a command")
	}
	b := &node{shared: x.n.shared, parent: x.n, at: x.n.at}
	b.branches = append(b.branches, b)
	return spawn(*x.self, b)
}

// handlerName names a raw handler: its function for an http.HandlerFunc, otherwise
// its type, since only a func value has a code pointer.
func handlerName(h http.Handler) string {
	if isNil(h) {
		return ""
	}
	v := reflect.ValueOf(h)
	if v.Kind() == reflect.Func {
		return funcName(v)
	}
	t := v.Type()
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if t.PkgPath() == "" || t.Name() == "" {
		return ""
	}
	return t.PkgPath() + "." + t.Name()
}

// Handler closes the chain with a raw net/http handler on HTTP.
func (e *Ext[S]) Handler(h http.Handler) {
	n := e.open().n
	if n.closed {
		return
	}
	n.closed = true
	if isNil(h) {
		n.fail("the handler is nil")
	}
	if len(n.allEvents()) > 0 {
		n.fail("Handler cannot be combined with ON")
	}
	for _, ch := range []string{"cli", "mcp", "cron", "ws", "grpc", "queue"} {
		if _, ok := n.address[ch]; ok {
			n.fail("Handler only supports HTTP, not %s", n.trigger(ch))
		}
	}
	if httpAddr, ok := n.address["http"]; !ok || httpAddr == "" {
		n.fail("Handler requires HTTP")
	} else if !isHTTPAddress(httpAddr) {
		n.fail("HTTP(%q) isn't an address such as %s", httpAddr, `"POST /todos"`)
	}
	info := &Info{
		At:      n.caller(),
		Doc:     n.doc,
		Func:    handlerName(h),
		In:      reflect.TypeFor[NoInput](),
		Out:     reflect.TypeFor[NoOutput](),
		n:       n,
		s:       n.shared,
		rawHTTP: h,
	}
	n.cmds = append(n.cmds, info)
}
