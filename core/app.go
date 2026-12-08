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
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-origo/origo/internal/channel"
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
type Doc struct{ Summary, Description, OperationID string }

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
// An extension can have Setup(*core.App) error. New calls it once.
// The chain copies extensions by value in spawn. Keep locks and other
// state that cannot be copied behind pointers.
type Ext[S any] struct {
	self *S
	n    *node
}

// Setup gives Core precedence over extension methods named Setup.
func (*Core[S]) Setup(*App) error { return nil }

type shared struct {
	channels     []Channel
	channelNames map[string]Channel
	nodes        []*node
	branches     []*node
	cmds         []*Info
	resolvers    map[resolverKey]*resolver
	resolverList []*resolver
	rules        map[string]map[reflect.Type]customRule
	types        map[reflect.Type]registeredType
	onBuild      []func(*Info) error
	openapi      []func(*openapi.Document)
	skip         []string // extension method prefixes excluded from caller()
	errs         []error
	buildOnce    sync.Once
	frozen       atomic.Bool
	done         atomic.Bool
	setupDepth   int
	buildErr     error
}

type node struct {
	*shared
	parent      *node
	at          string
	middlewares []*middleware
	address     map[string]string
	meta        map[any]any
	doc         Doc
	chain       bool
	closed      bool
	reused      bool
}

// New configures an app and its channels. S must be a struct that embeds
// Core[S] by value. For a non-struct S, New returns nil.
func New[S any](app S, channels ...Channel) *S {
	n := &node{shared: &shared{
		channelNames: map[string]Channel{},
		resolvers:    map[resolverKey]*resolver{},
		rules:        map[string]map[reflect.Type]customRule{},
		types:        map[reflect.Type]registeredType{},
	}}
	t := reflect.TypeFor[S]()
	if t.Kind() != reflect.Struct {
		return nil
	}
	coreType := reflect.TypeFor[Core[S]]()
	extType := reflect.TypeFor[Ext[S]]()
	hasCore := false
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
			if f.Anonymous && f.Type == coreType {
				hasCore = true
			}
			name, _, _ := strings.Cut(f.Type.Name(), "[")
			prefix := f.Type.PkgPath() + "."
			n.skip = append(n.skip, prefix+"(*"+name+"[", prefix+"(*"+name+").",
				prefix+name+"[", prefix+name+".", prefix+name+").")
			if path := copyLockPath(f.Type, coreType, extType); path != "" {
				n.fail("%v.%s contains %s by value: keep locks and non-copyable state behind pointers", t, f.Name, path)
			}
		}
	}
	if !hasCore {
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
	self := &app
	fields := reflect.ValueOf(self).Elem()
	if err := bindFields(fields, self, n); err != nil {
		return self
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
	return self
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
		if !s.isInsideFrame(f.Function) || strings.HasSuffix(f.File, "_test.go") || !more {
			return fmt.Sprintf("%s:%d", filepath.Base(f.File), f.Line)
		}
	}
}

func (s *shared) isInsideFrame(fn string) bool {
	if strings.HasPrefix(fn, "reflect.") ||
		strings.HasPrefix(fn, "iter.") ||
		strings.HasPrefix(fn, "runtime.") ||
		strings.HasPrefix(fn, pkgPath+".") ||
		strings.HasPrefix(fn, modPath+"/internal/") ||
		strings.HasPrefix(fn, modPath+"/web.") ||
		strings.HasPrefix(fn, modPath+"/cli.") ||
		strings.HasPrefix(fn, modPath+"/mcp.") ||
		strings.HasPrefix(fn, modPath+"/openapi.") ||
		strings.HasPrefix(fn, modPath+"/cron.") ||
		strings.HasPrefix(fn, modPath+"/ws.") ||
		strings.HasPrefix(fn, modPath+"/grpc.") {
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

func (e *Ext[S]) connect(ch, address string) *S {
	x := e.open()
	if x.n.closed {
		return x.self
	}
	if _, ok := x.n.address[ch]; ok {
		x.n.fail("%s is already in this chain", strings.ToUpper(ch))
		return x.self
	}
	x.n.address[ch] = address
	return x.self
}

// HTTP is a method and a path, as in net/http: "POST /todos". Before Branch it is a prefix,
// such as "/admin".
func (e *Ext[S]) HTTP(pattern string) *S { return e.connect("http", pattern) }

// CLI is a name such as "todo create". Before Branch it is a prefix.
func (e *Ext[S]) CLI(name string) *S { return e.connect("cli", name) }

// MCP is the name of a tool, such as "todo_create". Before Branch it is a prefix.
func (e *Ext[S]) MCP(name string) *S { return e.connect("mcp", name) }

// Cron sets the schedule expression for a cron job, such as "@every 1m".
func (e *Ext[S]) Cron(spec string) *S { return e.connect("cron", spec) }

// WS is a WebSocket method name, such as "todo.create". Before Branch it is a prefix joined with ".".
func (e *Ext[S]) WS(name string) *S { return e.connect("ws", name) }

// GRPC is a full method, such as "todo.v1.Todos/Create". Before Branch it is the service, such as
// "todo.v1.Todos", and commands in the branch name only the method: GRPC("Create").
func (e *Ext[S]) GRPC(method string) *S { return e.connect("grpc", method) }

// Doc describes the command.
func (e *Ext[S]) Doc(d Doc) *S {
	x := e.open()
	if !x.n.closed {
		x.n.doc = d
	}
	return x.self
}

var noInputT = reflect.TypeFor[NoInput]()

func fillHookInput[I any](ctx context.Context, c *call, plan *inputPlan, inPool *atomic.Pointer[sync.Pool]) (I, error) {
	var in I
	if plan == nil || plan.isEmpty {
		return in, nil
	}
	if plan.poolSafe {
		p, slot := getInputSlot[I](inPool)
		err := fillInputValue(ctx, c.src, c, slot.ptr, slot.rv, plan)
		if err == nil {
			in = slot.val
		}
		var zeroIn I
		slot.val = zeroIn
		p.Put(slot)
		return in, err
	}
	var slowIn I
	if err := c.fill(ctx, &slowIn, plan); err != nil {
		return in, err
	}
	return slowIn, nil
}

// Before adds a hook for every channel and Call. It runs in registration order
// alongside middleware, before the command. Return ctx or a context derived
// from it to continue, or a declared error to stop the downstream execution.
func (e *Ext[S]) Before[I any, L failures](f func(context.Context, I) (context.Context, Result[L])) *S {
	x := e.open()
	if x.n.closed {
		return x.self
	}
	if f == nil {
		x.n.fail("the before hook is nil")
		return x.self
	}
	inType := reflect.TypeFor[I]()
	var l L
	mw := &middleware{at: x.n.caller(), in: inType, errs: l.list()}
	mw.before = func(ctx context.Context, c *call) (context.Context, error) {
		var in I
		if inType != noInputT {
			var err error
			in, err = fillHookInput[I](ctx, c, mw.input, &mw.inPool)
			if err != nil {
				return nil, err
			}
		}
		// The local assignment preserves the interface identity on Go 1.27.4.
		nextCtx, failed := f(ctx, in)
		if failed != nil {
			return nil, failed
		}
		if nextCtx == nil {
			return nil, errors.New("origo: Before hook returned nil context")
		}
		return nextCtx, nil
	}
	x.n.middlewares = append(x.n.middlewares, mw)
	return x.self
}

type middleware struct {
	channel string // Empty means all channels and Call.
	at      string
	in      reflect.Type
	input   *inputPlan
	errs    []Failure
	inPool  atomic.Pointer[sync.Pool]
	run     func(context.Context, *call, Next) error
	before  func(context.Context, *call) (context.Context, error)
}

func addMiddleware[S, I any, L failures](e *Ext[S], ch string, m func(context.Context, I, Next) Result[L]) *S {
	x := e.open()
	if x.n.closed {
		return x.self
	}
	if m == nil {
		x.n.fail("the middleware is nil")
		return x.self
	}
	inType := reflect.TypeFor[I]()
	var l L
	mw := &middleware{channel: ch, at: x.n.caller(), in: inType, errs: l.list()}
	if inType == noInputT {
		mw.run = func(ctx context.Context, _ *call, next Next) error {
			var in I
			// The local assignment preserves the interface identity on Go 1.27.4.
			err := m(ctx, in, next)
			return err
		}
	} else {
		mw.run = func(ctx context.Context, c *call, next Next) error {
			in, err := fillHookInput[I](ctx, c, mw.input, &mw.inPool)
			if err != nil {
				return err
			}
			// The local assignment preserves the interface identity on Go 1.27.4.
			failed := m(ctx, in, next)
			return failed
		}
	}
	x.n.middlewares = append(x.n.middlewares, mw)
	return x.self
}

// Timeout sets a per-invocation deadline on the chain. When the deadline
// expires while the parent context is still active and downstream returns
// context.DeadlineExceeded, the invocation fails with a timeout error.
func (e *Ext[S]) Timeout(d time.Duration) *S {
	x := e.open()
	if x.n.closed {
		return x.self
	}
	if d <= 0 {
		x.n.fail("Timeout needs a positive duration")
		return x.self
	}
	mw := &middleware{
		at:   x.n.caller(),
		in:   noInputT,
		errs: []Failure{requestTimeout{}},
	}
	mw.run = func(ctx context.Context, c *call, next Next) error {
		tctx, cancel := context.WithTimeout(ctx, d)
		defer cancel()
		err := next(tctx)
		if err != nil && tctx.Err() == context.DeadlineExceeded && ctx.Err() == nil && errors.Is(err, context.DeadlineExceeded) {
			var origin *Info
			if c != nil {
				origin = c.src.origin
			}
			return &Error{
				Category: CategoryTimeout,
				Code:     "timeout",
				Message:  "request timed out",
				builtin:  true,
				origin:   origin,
			}
		}
		return err
	}
	x.n.middlewares = append(x.n.middlewares, mw)
	return x.self
}

// With adds a middleware for every channel and Call. It is like a command, but it also gets next.
// A middleware may retry next sequentially. Downstream middleware and the command
// run again, successful resolver values are reused, and CLI confirmation is shared
// across attempts. Commands with side effects must account for repeated execution.
func (e *Ext[S]) With[I any, L failures](m func(context.Context, I, Next) Result[L]) *S {
	return addMiddleware(e, "", m)
}

// WithHTTP adds a middleware that runs, and adds inputs and errors, only on HTTP.
func (e *Ext[S]) WithHTTP[I any, L failures](m func(context.Context, I, Next) Result[L]) *S {
	return addMiddleware(e, "http", m)
}

// WithCLI adds a middleware that runs, and adds inputs and errors, only on the CLI.
func (e *Ext[S]) WithCLI[I any, L failures](m func(context.Context, I, Next) Result[L]) *S {
	return addMiddleware(e, "cli", m)
}

// WithMCP adds a middleware that runs, and adds inputs and errors, only on MCP.
func (e *Ext[S]) WithMCP[I any, L failures](m func(context.Context, I, Next) Result[L]) *S {
	return addMiddleware(e, "mcp", m)
}

// WithCron adds a middleware that runs, and adds inputs and errors, only on Cron.
func (e *Ext[S]) WithCron[I any, L failures](m func(context.Context, I, Next) Result[L]) *S {
	return addMiddleware(e, "cron", m)
}

// WithWS adds a middleware that runs, and adds inputs and errors, only on WebSocket.
func (e *Ext[S]) WithWS[I any, L failures](m func(context.Context, I, Next) Result[L]) *S {
	return addMiddleware(e, "ws", m)
}

// WithGRPC adds a middleware that runs, and adds inputs and errors, only on gRPC.
func (e *Ext[S]) WithGRPC[I any, L failures](m func(context.Context, I, Next) Result[L]) *S {
	return addMiddleware(e, "grpc", m)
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
	for ch, a := range x.n.address {
		if ch == "cron" {
			x.n.fail("CRON cannot be used as a Branch prefix")
			continue
		}
		if !matchPrefix(ch, a) {
			x.n.fail("%s(%q) isn't a prefix such as %s", strings.ToUpper(ch), a, examples[ch])
		}
	}
	if x.n.doc != (Doc{}) {
		x.n.fail("Doc is only for a command")
	}
	b := &node{shared: x.n.shared, parent: x.n, at: x.n.at}
	b.branches = append(b.branches, b)
	return spawn(*x.self, b)
}

var (
	examples = map[string]string{"http": `"/admin"`, "cli": `"admin"`, "mcp": `"admin"`, "cron": `"@every 1m"`, "ws": `"admin"`, "grpc": `"admin.v1.Admin"`}
	joins    = map[string]string{"http": "", "cli": " ", "mcp": "_", "cron": "", "ws": ".", "grpc": "/"}
)

func isRegexSpace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\f'
}

func isMCPByte(c byte) bool {
	return isASCIILetter(c) || (c >= '0' && c <= '9') || c == '_' || c == '-'
}

func isHTTPPrefix(s string) bool {
	if len(s) < 2 || s[0] != '/' || s[len(s)-1] == '/' {
		return false
	}
	for i := 1; i < len(s); i++ {
		c := s[i]
		if isRegexSpace(c) || (c == '/' && s[i-1] == '/') {
			return false
		}
	}
	return true
}

func isHTTPAddress(s string) bool {
	method, path, ok := strings.Cut(s, " ")
	if !ok || path == "" || path[0] != '/' {
		return false
	}
	switch method {
	case "GET", "POST", "PUT", "PATCH", "DELETE", "HEAD", "OPTIONS":
	default:
		return false
	}
	for i := 1; i < len(path); i++ {
		if isRegexSpace(path[i]) {
			return false
		}
	}
	return true
}

func isCLIAddress(s string) bool {
	if s == "" {
		return false
	}
	start := true
	for i := range len(s) {
		c := s[i]
		if start {
			if isRegexSpace(c) || c == '-' {
				return false
			}
			start = false
			continue
		}
		if c == ' ' {
			start = true
			continue
		}
		if isRegexSpace(c) {
			return false
		}
	}
	return !start
}

func isMCPAddress(s string) bool {
	if s == "" {
		return false
	}
	for i := range len(s) {
		if !isMCPByte(s[i]) {
			return false
		}
	}
	return true
}

func isWSAddress(s string) bool {
	if s == "" {
		return false
	}
	start := true
	for i := range len(s) {
		c := s[i]
		if c == '.' {
			if start {
				return false
			}
			start = true
			continue
		}
		if !isMCPByte(c) {
			return false
		}
		start = false
	}
	return !start
}

func isCronAddress(s string) bool {
	if s == "" || isRegexSpace(s[0]) {
		return false
	}
	return strings.IndexByte(s[1:], '\n') < 0
}

func isGRPCIdent(s string) bool {
	if s == "" || (!isASCIILetter(s[0]) && s[0] != '_') {
		return false
	}
	for i := 1; i < len(s); i++ {
		c := s[i]
		if !isASCIILetter(c) && (c < '0' || c > '9') && c != '_' {
			return false
		}
	}
	return true
}

func isGRPCPrefix(s string) bool {
	if s == "" {
		return false
	}
	for part := range strings.SplitSeq(s, ".") {
		if !isGRPCIdent(part) {
			return false
		}
	}
	return true
}

func isGRPCAddress(s string) bool {
	if service, method, ok := strings.Cut(s, "/"); ok {
		return isGRPCPrefix(service) && isGRPCIdent(method)
	}
	return isGRPCIdent(s)
}

func matchPrefix(ch, s string) bool {
	switch ch {
	case "http":
		return isHTTPPrefix(s)
	case "cli":
		return isCLIAddress(s)
	case "mcp":
		return isMCPAddress(s)
	case "ws":
		return isWSAddress(s)
	case "grpc":
		return isGRPCPrefix(s)
	default:
		return false
	}
}

func matchAddress(ch, s string) bool {
	switch ch {
	case "http":
		return isHTTPAddress(s)
	case "cli":
		return isCLIAddress(s)
	case "mcp":
		return isMCPAddress(s)
	case "cron":
		return isCronAddress(s)
	case "ws":
		return isWSAddress(s)
	case "grpc":
		return isGRPCAddress(s)
	default:
		return false
	}
}

type resolverKey struct {
	ext string
	t   reflect.Type
}

type resolver struct {
	key    resolverKey
	at     string
	in     reflect.Type
	input  *inputPlan
	errs   []Failure
	inPool atomic.Pointer[sync.Pool]
	run    func(context.Context, *call) (resolvedValue, error)
}

func packResolvedString(v string) resolvedValue { return resolvedValue{kind: resolvedString, str: v} }
func packResolvedInt(v int) resolvedValue       { return resolvedValue{kind: resolvedInt, i64: int64(v)} }
func packResolvedInt64(v int64) resolvedValue   { return resolvedValue{kind: resolvedInt, i64: v} }
func packResolvedUint64(v uint64) resolvedValue { return resolvedValue{kind: resolvedUint, u64: v} }
func packResolvedBool(v bool) resolvedValue     { return resolvedValue{kind: resolvedBool, b: v} }

func scalarResolverRun[I, V any, L failures](
	inType reflect.Type,
	r *resolver,
	fn func(context.Context, I) (V, Result[L]),
	pack func(V) resolvedValue,
) func(context.Context, *call) (resolvedValue, error) {
	if inType == noInputT {
		return func(ctx context.Context, _ *call) (resolvedValue, error) {
			var in I
			// The local assignment preserves the interface identity on Go 1.27.4.
			v, failed := fn(ctx, in)
			if failed != nil {
				return resolvedValue{}, failed
			}
			return pack(v), nil
		}
	}
	return func(ctx context.Context, c *call) (resolvedValue, error) {
		in, err := fillResolverInput[I](ctx, c, r)
		if err != nil {
			return resolvedValue{}, err
		}
		// The local assignment preserves the interface identity on Go 1.27.4.
		v, failed := fn(ctx, in)
		if failed != nil {
			return resolvedValue{}, failed
		}
		return pack(v), nil
	}
}

func fillResolverInput[I any](ctx context.Context, c *call, r *resolver) (I, error) {
	var in I
	if r.input == nil || r.input.isEmpty {
		return in, nil
	}
	if r.input.poolSafe {
		p, slot := getInputSlot[I](&r.inPool)
		err := fillInputValue(ctx, c.src, c, slot.ptr, slot.rv, r.input)
		if err == nil {
			in = slot.val
		}
		var zeroIn I
		slot.val = zeroIn
		p.Put(slot)
		return in, err
	}
	var slowIn I
	if err := c.fill(ctx, &slowIn, r.input); err != nil {
		return in, err
	}
	return slowIn, nil
}

// Resolver registers a function for an ext field with the given name and output type.
func (e *Ext[S]) Resolver[I, V any, L failures](name string, f func(context.Context, I) (V, Result[L])) {
	n := e.change()
	if f == nil {
		n.fail("the resolver is nil")
		return
	}
	valType := reflect.TypeFor[V]()
	key := resolverKey{name, valType}
	if name == "" {
		n.fail("Resolver needs a name")
		return
	}
	if prev := n.resolvers[key]; prev != nil {
		n.fail("only one can give ext:%q of type %v: already registered at %s", name, key.t, prev.at)
		return
	}
	inType := reflect.TypeFor[I]()
	var l L
	r := &resolver{key: key, at: n.caller(), in: inType, errs: l.list()}
	switch sf := any(f).(type) {
	case func(context.Context, I) (string, Result[L]):
		r.run = scalarResolverRun(inType, r, sf, packResolvedString)
	case func(context.Context, I) (int, Result[L]):
		r.run = scalarResolverRun(inType, r, sf, packResolvedInt)
	case func(context.Context, I) (int64, Result[L]):
		r.run = scalarResolverRun(inType, r, sf, packResolvedInt64)
	case func(context.Context, I) (uint64, Result[L]):
		r.run = scalarResolverRun(inType, r, sf, packResolvedUint64)
	case func(context.Context, I) (bool, Result[L]):
		r.run = scalarResolverRun(inType, r, sf, packResolvedBool)
	default:
		if valType.Kind() == reflect.Interface {
			zeroVal := reflect.Zero(valType)
			if inType == noInputT {
				r.run = func(ctx context.Context, _ *call) (resolvedValue, error) {
					var in I
					// The local assignment preserves the interface identity on Go 1.27.4.
					v, failed := f(ctx, in)
					if failed != nil {
						return resolvedValue{}, failed
					}
					if rv := reflect.ValueOf(v); rv.IsValid() {
						return resolvedValue{kind: resolvedReflect, rv: rv}, nil
					}
					return resolvedValue{kind: resolvedReflect, rv: zeroVal}, nil
				}
			} else {
				r.run = func(ctx context.Context, c *call) (resolvedValue, error) {
					in, err := fillResolverInput[I](ctx, c, r)
					if err != nil {
						return resolvedValue{}, err
					}
					// The local assignment preserves the interface identity on Go 1.27.4.
					v, failed := f(ctx, in)
					if failed != nil {
						return resolvedValue{}, failed
					}
					if rv := reflect.ValueOf(v); rv.IsValid() {
						return resolvedValue{kind: resolvedReflect, rv: rv}, nil
					}
					return resolvedValue{kind: resolvedReflect, rv: zeroVal}, nil
				}
			}
		} else {
			if inType == noInputT {
				r.run = func(ctx context.Context, _ *call) (resolvedValue, error) {
					var in I
					// The local assignment preserves the interface identity on Go 1.27.4.
					v, failed := f(ctx, in)
					if failed != nil {
						return resolvedValue{}, failed
					}
					return resolvedValue{kind: resolvedReflect, rv: reflect.ValueOf(v)}, nil
				}
			} else {
				r.run = func(ctx context.Context, c *call) (resolvedValue, error) {
					in, err := fillResolverInput[I](ctx, c, r)
					if err != nil {
						return resolvedValue{}, err
					}
					// The local assignment preserves the interface identity on Go 1.27.4.
					v, failed := f(ctx, in)
					if failed != nil {
						return resolvedValue{}, failed
					}
					return resolvedValue{kind: resolvedReflect, rv: reflect.ValueOf(v)}, nil
				}
			}
		}
	}
	n.resolvers[key] = r
	n.resolverList = append(n.resolverList, r)
}

// Decorate registers a constant value resolver for an ext field with the given name and type.
func (e *Ext[S]) Decorate[V any](name string, value V) {
	n := e.change()
	key := resolverKey{name, reflect.TypeFor[V]()}
	if name == "" {
		n.fail("Resolver needs a name")
		return
	}
	if prev := n.resolvers[key]; prev != nil {
		n.fail("only one can give ext:%q of type %v: already registered at %s", name, key.t, prev.at)
		return
	}
	var val resolvedValue
	switch v := any(value).(type) {
	case string:
		val = packResolvedString(v)
	case int:
		val = packResolvedInt(v)
	case int64:
		val = packResolvedInt64(v)
	case uint64:
		val = packResolvedUint64(v)
	case bool:
		val = packResolvedBool(v)
	default:
		val = resolvedValue{kind: resolvedReflect, rv: reflect.ValueOf(&value).Elem()}
	}
	r := &resolver{
		key: key,
		at:  n.caller(),
		in:  noInputT,
		run: func(context.Context, *call) (resolvedValue, error) {
			return val, nil
		},
	}
	n.resolvers[key] = r
	n.resolverList = append(n.resolverList, r)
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
	for _, ch := range []string{"cli", "mcp", "cron", "ws", "grpc"} {
		if _, ok := n.address[ch]; ok {
			n.fail("Handler only supports HTTP, not %s", strings.ToUpper(ch))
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
		In:      reflect.TypeFor[NoInput](),
		Out:     reflect.TypeFor[NoOutput](),
		n:       n,
		s:       n.shared,
		rawHTTP: h,
	}
	n.cmds = append(n.cmds, info)
}

type registeredType struct {
	schema *Schema
	at     string
}

// Type describes a type that reads its own text or JSON.
func (e *Ext[S]) Type[T any](schema Schema) {
	n := e.change()
	t := reflect.TypeFor[T]()
	switch prev, exists := n.types[t]; {
	case exists:
		n.fail("the type %v is already registered at %s", t, prev.at)
	case t != timeT && t != durationT && !reads(t):
		n.fail("the type %v must read its own text or JSON", t)
	default:
		n.types[t] = registeredType{schema: cloneSchema(&schema), at: n.caller()}
	}
}

// Rule adds validate:"name" and validate:"name=arg", for fields of type T.
func (e *Ext[S]) Rule[T any](name string, check func(v T, arg string) error) {
	n := e.change()
	if check == nil {
		n.fail("the rule %q has a nil check", name)
		return
	}
	_, builtin := builtinRules[name]
	if name == "" || builtin {
		n.fail("the rule %q can't be added: it has no name, or it already exists", name)
		return
	}
	t := reflect.TypeFor[T]()
	byType := n.rules[name]
	if prev, exists := byType[t]; exists {
		n.fail("the rule %q for %v is already registered at %s", name, t, prev.at)
		return
	}
	if byType == nil {
		byType = make(map[reflect.Type]customRule)
		n.rules[name] = byType
	}
	byType[t] = customRule{at: n.caller(), check: func(v any, arg string) error { return check(v.(T), arg) }}
}

// OnBuild checks each command during Build. Returning an error stops Build.
// Calling Build, Commands, or web.Spec on the same app from the hook deadlocks
// on the in-progress Build. Use the supplied Info to inspect the command.
func (e *Ext[S]) OnBuild(f func(*Info) error) {
	n := e.change()
	if f == nil {
		n.fail("OnBuild hook is nil")
		return
	}
	n.onBuild = append(n.onBuild, f)
}

// OnOpenAPI changes the document once it is complete. The hook runs during Build
// and must not call Build, Commands, or web.Spec re-entrantly.
func (e *Ext[S]) OnOpenAPI(f func(*openapi.Document)) {
	n := e.change()
	if f == nil {
		n.fail("OnOpenAPI hook is nil")
		return
	}
	n.openapi = append(n.openapi, f)
}

// Core repeats the methods of Ext. Otherwise they would be ambiguous in an App with extensions.

// HTTP sets the HTTP address or prefix.
func (c *Core[S]) HTTP(pattern string) *S { return c.Ext.HTTP(pattern) }

// CLI sets the CLI address or prefix.
func (c *Core[S]) CLI(name string) *S { return c.Ext.CLI(name) }

// MCP sets the MCP address or prefix.
func (c *Core[S]) MCP(name string) *S { return c.Ext.MCP(name) }

// Cron sets the cron schedule expression.
func (c *Core[S]) Cron(spec string) *S { return c.Ext.Cron(spec) }

// WS sets the WebSocket method name or prefix.
func (c *Core[S]) WS(name string) *S { return c.Ext.WS(name) }

// GRPC sets the gRPC method or service prefix.
func (c *Core[S]) GRPC(method string) *S { return c.Ext.GRPC(method) }

// Doc describes the command.
func (c *Core[S]) Doc(d Doc) *S { return c.Ext.Doc(d) }

// Set attaches metadata to the chain.
func (c *Core[S]) Set(key, value any) *S { return c.Ext.Set(key, value) }

// Chain adds several changes to a single chain.
func (c *Core[S]) Chain(f func(*App)) *S { return c.Ext.Chain(f) }

// Branch closes the chain with a branch.
func (c *Core[S]) Branch() *S { return c.Ext.Branch() }

// Before adds a hook before the command for every channel and Call.
func (c *Core[S]) Before[I any, L failures](f func(context.Context, I) (context.Context, Result[L])) *S {
	return c.Ext.Before(f)
}

// With adds middleware for every channel and Call.
func (c *Core[S]) With[I any, L failures](m func(context.Context, I, Next) Result[L]) *S {
	return c.Ext.With(m)
}

// WithHTTP adds HTTP middleware.
func (c *Core[S]) WithHTTP[I any, L failures](m func(context.Context, I, Next) Result[L]) *S {
	return c.Ext.WithHTTP(m)
}

// WithCLI adds CLI middleware.
func (c *Core[S]) WithCLI[I any, L failures](m func(context.Context, I, Next) Result[L]) *S {
	return c.Ext.WithCLI(m)
}

// WithMCP adds MCP middleware.
func (c *Core[S]) WithMCP[I any, L failures](m func(context.Context, I, Next) Result[L]) *S {
	return c.Ext.WithMCP(m)
}

// WithCron adds Cron middleware.
func (c *Core[S]) WithCron[I any, L failures](m func(context.Context, I, Next) Result[L]) *S {
	return c.Ext.WithCron(m)
}

// WithWS adds WebSocket middleware.
func (c *Core[S]) WithWS[I any, L failures](m func(context.Context, I, Next) Result[L]) *S {
	return c.Ext.WithWS(m)
}

// WithGRPC adds gRPC middleware.
func (c *Core[S]) WithGRPC[I any, L failures](m func(context.Context, I, Next) Result[L]) *S {
	return c.Ext.WithGRPC(m)
}

// Timeout sets a per-invocation deadline on the chain.
func (c *Core[S]) Timeout(d time.Duration) *S { return c.Ext.Timeout(d) }

// Command closes the chain with a typed command.
func (c *Core[S]) Command[I, O any, L failures](f func(context.Context, I) (O, Result[L])) *Command[I, O] {
	return c.Ext.Command(f)
}

// Handler closes the chain with a raw net/http handler on HTTP.
func (c *Core[S]) Handler(h http.Handler) { c.Ext.Handler(h) }

// Resolver registers a function for an ext field.
func (c *Core[S]) Resolver[I, V any, L failures](name string, f func(context.Context, I) (V, Result[L])) {
	c.Ext.Resolver(name, f)
}

// Decorate registers a constant value resolver for an ext field.
func (c *Core[S]) Decorate[V any](name string, value V) { c.Ext.Decorate(name, value) }

// Type describes a type that reads its own text or JSON.
func (c *Core[S]) Type[T any](schema Schema) { c.Ext.Type[T](schema) }

// Rule registers a validation rule.
func (c *Core[S]) Rule[T any](name string, check func(v T, arg string) error) {
	c.Ext.Rule(name, check)
}

// OnBuild registers a command check. See Ext.OnBuild for Build reentrancy rules.
func (c *Core[S]) OnBuild(f func(*Info) error) { c.Ext.OnBuild(f) }

// OnOpenAPI registers an OpenAPI document hook. See Ext.OnOpenAPI for Build reentrancy rules.
func (c *Core[S]) OnOpenAPI(f func(*openapi.Document)) { c.Ext.OnOpenAPI(f) }

// Built is what a channel gets from Build: the commands connected to it.
type Built struct {
	Commands []*Info
	s        *shared
}

// EditOpenAPI runs the functions given to OnOpenAPI.
func (b *Built) EditOpenAPI(doc *openapi.Document) {
	for _, f := range b.s.openapi {
		f(doc)
	}
}

// HasChannel reports whether the named channel is attached to this app.
func (b *Built) HasChannel(_ channel.Key, name string) bool {
	return b.s.channelNames[name] != nil
}

// Build validates the app and attaches its channels once. Build hooks and
// channel attachment must use the metadata supplied to them during Build.
// Calling Build, Commands, or web.Spec on the same app from an OnBuild hook
// deadlocks on the in-progress Build.
func (c *Core[S]) Build() error {
	if c == nil || c.n == nil {
		return errors.New("origo: this app was not made by New")
	}
	s := c.n.shared
	if s.setupDepth > 0 {
		return errors.New("origo: cannot call Build inside Setup or Chain")
	}
	s.buildOnce.Do(func() {
		defer s.done.Store(true)
		defer func() {
			if p := recover(); p != nil {
				s.buildErr = fmt.Errorf("origo: panic during Build: %v\n%s", p, debug.Stack())
			}
		}()
		s.frozen.Store(true)
		s.buildErr = s.build()
	})
	return s.buildErr
}

// Commands builds the app and returns a copy of the command list.
// Calling Commands from an OnBuild hook on the same app deadlocks.
func (c *Core[S]) Commands() []*Info {
	if c.Build() != nil || !c.n.done.Load() {
		return nil
	}
	return slices.Clone(c.n.cmds)
}

// Channel builds the app and retrieves a configured channel by name.
func (c *Core[S]) Channel(_ channel.Key, name string) (Channel, error) {
	if err := c.Build(); err != nil {
		return nil, err
	}
	if ch := c.n.channelNames[name]; ch != nil {
		return ch, nil
	}
	return nil, fmt.Errorf("origo: the app has no channel %q", name)
}

func (s *shared) validateBuild() error {
	errs := slices.Clone(s.errs)
	for _, n := range s.nodes {
		if !n.closed {
			errs = append(errs, fmt.Errorf("%s: this chain isn't closed: add Command or Branch", n.at))
		}
		for _, m := range n.middlewares {
			if m.channel != "" && s.channelNames[m.channel] == nil {
				errs = append(errs, fmt.Errorf("%s: the app doesn't have the channel %s: pass it to New", m.at, strings.ToUpper(m.channel)))
			}
			var err error
			m.input, err = s.compileInput(m.in, false)
			if err != nil {
				errs = append(errs, fmt.Errorf("%s: %w", m.at, err))
			}
		}
	}
	for _, b := range s.branches {
		if !slices.ContainsFunc(s.cmds, func(c *Info) bool { return slices.Contains(c.n.above(), b) }) {
			errs = append(errs, fmt.Errorf("%s: this branch has no commands", b.at))
		}
	}
	for _, n := range s.nodes {
		for _, m := range n.middlewares {
			if m.channel == "" || s.channelNames[m.channel] == nil {
				continue
			}
			if !slices.ContainsFunc(s.cmds, func(c *Info) bool {
				return c.Address(m.channel) != "" && slices.Contains(c.n.above(), n)
			}) {
				ch := strings.ToUpper(m.channel)
				errs = append(errs, fmt.Errorf("%s: With%s has no %s commands", m.at, ch, ch))
			}
		}
	}
	for _, r := range s.resolverList {
		var err error
		r.input, err = s.compileInput(r.in, false)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: resolver %q: %w", r.at, r.key.ext, err))
		}
	}
	for _, r := range s.resolverList {
		var v View
		p := plan{s: s, view: &v}
		if err := p.resolver(r); err != nil {
			errs = append(errs, fmt.Errorf("%s: resolver %q: %w", r.at, r.key.ext, err))
		}
	}
	places := map[string]string{}
	for _, c := range s.cmds {
		if err := c.plan(); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", c.At, err))
		}
		for _, ch := range channel.Names {
			if _, exposed := c.n.address[ch]; !exposed {
				continue
			}
			if ch != "cron" {
				place := ch + " " + strings.TrimSpace(c.Method(ch)+" "+c.Address(ch))
				if prev, exists := places[place]; exists {
					errs = append(errs, fmt.Errorf("%s: %s is already used at %s", c.At, place, prev))
				} else {
					places[place] = c.At
				}
			}
			if s.channelNames[ch] == nil {
				errs = append(errs, fmt.Errorf("%s: the app doesn't have the channel %s: pass it to New", c.At, strings.ToUpper(ch)))
			}
		}
	}
	return errors.Join(errs...)
}

func (s *shared) build() error {
	if err := s.validateBuild(); err != nil {
		return err
	}
	var errs []error
	for _, cmd := range s.cmds {
		for _, hook := range s.onBuild {
			if err := hook(cmd); err != nil {
				errs = append(errs, fmt.Errorf("%s: %w", cmd.At, err))
			}
		}
	}
	if err := errors.Join(errs...); err != nil {
		return err
	}
	for _, ch := range s.channels {
		b := &Built{s: s}
		for _, cmd := range s.cmds {
			if cmd.Address(ch.Name()) != "" {
				b.Commands = append(b.Commands, cmd)
			}
		}
		if err := ch.Attach(channel.Key{}, b); err != nil {
			errs = append(errs, fmt.Errorf("attach %s: %w", ch.Name(), err))
		}
	}
	if err := errors.Join(errs...); err != nil {
		return err
	}
	var mounters []channel.HTTPMounter
	for _, ch := range s.channels {
		if m, ok := ch.(channel.HTTPMounter); ok {
			mounters = append(mounters, m)
		}
	}
	for _, ch := range s.channels {
		if r, ok := ch.(channel.HTTPReceiver); ok {
			if err := r.Mount(channel.Key{}, slices.Clone(mounters)); err != nil {
				errs = append(errs, fmt.Errorf("mount on %s: %w", ch.Name(), err))
			}
		}
	}
	if err := errors.Join(errs...); err != nil {
		return err
	}
	s.onBuild = nil
	s.branches = nil
	s.nodes = nil
	return nil
}
