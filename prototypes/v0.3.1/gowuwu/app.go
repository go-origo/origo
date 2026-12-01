// Package gowuwu takes commands and connects them to channels.
//
// A chain describes what comes next. Command or Branch closes it:
//
//	create := app.HTTP("POST /todos").CLI("todo create").Command(todo.Create)
//	admin := app.HTTP("/admin").CLI("admin").WithAuth().Branch()
package gowuwu

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"slices"
	"strings"

	"github.com/gowuwu/gowuwu/internal/channel"
	"github.com/gowuwu/gowuwu/openapi"
)

type (
	// NoInput is for functions without an input.
	NoInput struct{}
	// NoOutput is for commands without an output.
	NoOutput struct{}
	// Next goes on to the next middleware, or to the command.
	Next = func(context.Context) error
	// Schema describes a type.
	Schema = openapi.Schema
)

// Doc describes a command.
type Doc struct{ Summary, Description string }

// Channel is HTTP, CLI or MCP. Only gowuwu can write one.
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
// An extension can have Setup(*gowuwu.App) error. New calls it once.
type Ext[S any] struct {
	self *S
	n    *node
}

// Setup is here only to hide the ones of the extensions: Go makes them ambiguous in an App.
func (*Core[S]) Setup(*App) error { return nil }

type shared struct {
	channels  []Channel
	nodes     []*node // chains
	branches  []*node
	cmds      []*Info
	resolvers map[resolverKey]*resolver
	rules     map[string]customRule
	types     map[reflect.Type]*Schema
	onBuild   []func(*Info) error
	openapi   []func(*openapi.Document)
	skip      []string // methods of the extensions, for caller
	errs      []error
	built     bool
	buildErr  error
}

// node is the app, a branch or a chain. A chain becomes a command, or what is above a branch.
type node struct {
	*shared
	parent      *node
	at          string
	middlewares []*middleware
	address     map[string]string // by channel
	meta        map[any]any
	doc         Doc
	chain       bool
	closed      bool
	reused      bool
}

// New makes an app with the configs of its extensions, and with its channels.
func New[S any](app S, channels ...Channel) *S {
	n := &node{shared: &shared{
		channels:  channels,
		resolvers: map[resolverKey]*resolver{},
		rules:     map[string]customRule{},
		types:     map[reflect.Type]*Schema{},
	}}
	t := reflect.TypeFor[S]()
	for f := range t.Fields() {
		if !f.IsExported() || !reflect.PointerTo(f.Type).Implements(reflect.TypeFor[binder]()) {
			n.fail("%v.%s must be exported, and must be gowuwu.Core or an extension", t, f.Name)
			continue
		}
		name, _, _ := strings.Cut(f.Type.Name(), "[")
		n.skip = append(n.skip, f.Type.PkgPath()+".(*"+name+"[")
	}
	seen := map[string]bool{}
	for _, c := range channels {
		if c == nil || seen[c.Name()] {
			n.fail("New: a channel is nil, or is there twice")
			continue
		}
		seen[c.Name()] = true
	}
	self := spawn(app, n)
	v := reflect.ValueOf(self).Elem()
	for f, x := range v.Fields() {
		if !f.IsExported() {
			continue
		}
		if e, ok := x.Addr().Interface().(interface{ Setup(*App) error }); ok {
			if err := e.Setup(spawn(App{}, n)); err != nil {
				n.errs = append(n.errs, fmt.Errorf("%v: %w", f.Type, err))
			}
		}
	}
	return self
}

type binder interface{ bind(any, *node) error }

func (e *Ext[S]) bind(self any, n *node) error {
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
	for f, x := range reflect.ValueOf(self).Elem().Fields() {
		if !f.IsExported() {
			continue
		}
		if b, ok := x.Addr().Interface().(binder); ok {
			if err := b.bind(self, n); err != nil {
				n.fail("%v.%s %w", reflect.TypeFor[S](), f.Name, err)
			}
		}
	}
	return self
}

func (n *node) fail(format string, args ...any) {
	n.errs = append(n.errs, fmt.Errorf(n.caller()+": "+format, args...))
}

// caller is the user's line: the first one outside the framework and the extensions.
func (s *shared) caller() string {
	pcs := make([]uintptr, 32)
	frames := runtime.CallersFrames(pcs[:runtime.Callers(2, pcs)])
	for {
		f, more := frames.Next()
		inside := strings.HasPrefix(f.Function, pkgPath+".") || strings.HasPrefix(f.Function, pkgPath+"/") ||
			slices.ContainsFunc(s.skip, func(p string) bool { return strings.HasPrefix(f.Function, p) })
		if !inside || !more {
			return fmt.Sprintf("%s:%d", filepath.Base(f.File), f.Line)
		}
	}
}

// change stops everything after Build.
func (e *Ext[S]) change() *node {
	if e.n == nil {
		panic("gowuwu: this app was not made by New")
	}
	if e.n.built {
		panic("gowuwu: " + e.n.caller() + ": the app is already built, so it can't change")
	}
	return e.n
}

// open goes on with a chain, or starts one if this is the app or a branch. A chain never
// changes the place where it started.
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

// ---- the chain

func (e *Ext[S]) connect(ch, address string) *S {
	x := e.open()
	if _, ok := x.n.address[ch]; ok && !x.n.closed {
		x.n.fail("%s is already in this chain", strings.ToUpper(ch))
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

// Doc describes the command.
func (e *Ext[S]) Doc(d Doc) *S {
	x := e.open()
	x.n.doc = d
	return x.self
}

type middleware struct {
	channel string // "" means all channels and Call
	at      string
	in      reflect.Type
	errs    []Failure
	run     func(context.Context, *call, Next) error
}

func addMiddleware[S, I any, L failures](e *Ext[S], ch string, m func(context.Context, I, Next) Result[L]) *S {
	var l L
	x := e.open()
	x.n.middlewares = append(x.n.middlewares, &middleware{ch, x.n.caller(), reflect.TypeFor[I](), l.list(),
		func(ctx context.Context, c *call, next Next) error {
			var in I
			if err := c.fill(ctx, &in); err != nil {
				return err
			}
			err := m(ctx, in, next) // not "return m(...)": see the Go bug in IDEADX-0.3.md
			return err
		}})
	return x.self
}

// With adds a middleware for every channel and Call. It is like a command, but it also gets next.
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

// Set attaches metadata to the chain, inherited by commands in a branch. Extensions use it with OnBuild.
func (e *Ext[S]) Set(key, value any) *S {
	x := e.open()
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
	f(spawn(App{}, x.n))
	if x.n.closed {
		x.n.fail("Chain can't close the chain: the user does it, with Command or Branch")
	}
	return x.self
}

// Branch closes the chain. The branch has its middleware, and its addresses as prefixes.
func (e *Ext[S]) Branch() *S {
	x := e.open()
	x.n.closed = true
	for ch, a := range x.n.address {
		if !prefixes[ch].MatchString(a) {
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
	prefixes = map[string]*regexp.Regexp{
		"http": regexp.MustCompile(`^(/[^/\s]+)+$`),
		"cli":  regexp.MustCompile(`^[^\s-]\S*( [^\s-]\S*)*$`),
		"mcp":  regexp.MustCompile(`^[A-Za-z0-9_-]+$`),
	}
	addresses = map[string]*regexp.Regexp{
		"http": regexp.MustCompile(`^(GET|POST|PUT|PATCH|DELETE) /\S*$`),
		"cli":  prefixes["cli"],
		"mcp":  prefixes["mcp"],
	}
	examples = map[string]string{"http": `"/admin"`, "cli": `"admin"`, "mcp": `"admin"`}
	joins    = map[string]string{"http": "", "cli": " ", "mcp": "_"}
)

// ---- what else an extension, or the user, can add

type resolverKey struct {
	ext string
	t   reflect.Type
}

type resolver struct {
	in   reflect.Type
	errs []Failure
	run  func(context.Context, *call) (reflect.Value, error)
}

// Resolver registers the function that makes a value, for the fields with ext:"name" of type
// V. The function is like a command. In each call it runs at most once, if an input needs it.
func (e *Ext[S]) Resolver[I, V any, L failures](name string, f func(context.Context, I) (V, Result[L])) {
	var l L
	n := e.change()
	k := resolverKey{name, reflect.TypeFor[V]()}
	if name == "" || n.resolvers[k] != nil {
		n.fail("Resolver needs a name, and only one can give ext:%q of type %v", name, k.t)
		return
	}
	n.resolvers[k] = &resolver{reflect.TypeFor[I](), l.list(), func(ctx context.Context, c *call) (reflect.Value, error) {
		var in I
		if err := c.fill(ctx, &in); err != nil {
			return reflect.Value{}, err
		}
		v, err := f(ctx, in)
		return reflect.ValueOf(&v).Elem(), err
	}}
}

// Type tells every channel how to describe a type that reads and writes its own text or JSON.
func (e *Ext[S]) Type[T any](schema Schema) { e.change().types[reflect.TypeFor[T]()] = &schema }

// Rule adds validate:"name" and validate:"name=arg", for fields of type T.
func (e *Ext[S]) Rule[T any](name string, check func(v T, arg string) error) {
	n := e.change()
	if _, ok := n.rules[name]; ok || slices.Contains([]string{"", "required", "omitempty", "min", "max"}, name) {
		n.fail("the rule %q can't be added: it has no name, or it already exists", name)
		return
	}
	n.rules[name] = customRule{reflect.TypeFor[T](), func(v any, arg string) error { return check(v.(T), arg) }}
}

// OnBuild checks each command during Build. Returning an error stops Build.
func (e *Ext[S]) OnBuild(f func(*Info) error) {
	n := e.change()
	n.onBuild = append(n.onBuild, f)
}

// OnOpenAPI changes the document once it is complete.
func (e *Ext[S]) OnOpenAPI(f func(*openapi.Document)) {
	n := e.change()
	n.openapi = append(n.openapi, f)
}

// Core repeats the methods of Ext. Otherwise they would be ambiguous in an App with extensions.

func (c *Core[S]) HTTP(pattern string) *S { return c.Ext.HTTP(pattern) }
func (c *Core[S]) CLI(name string) *S     { return c.Ext.CLI(name) }
func (c *Core[S]) MCP(name string) *S     { return c.Ext.MCP(name) }
func (c *Core[S]) Doc(d Doc) *S           { return c.Ext.Doc(d) }
func (c *Core[S]) Set(key, value any) *S  { return c.Ext.Set(key, value) }
func (c *Core[S]) Branch() *S             { return c.Ext.Branch() }
func (c *Core[S]) With[I any, L failures](m func(context.Context, I, Next) Result[L]) *S {
	return c.Ext.With(m)
}
func (c *Core[S]) WithHTTP[I any, L failures](m func(context.Context, I, Next) Result[L]) *S {
	return c.Ext.WithHTTP(m)
}
func (c *Core[S]) WithCLI[I any, L failures](m func(context.Context, I, Next) Result[L]) *S {
	return c.Ext.WithCLI(m)
}
func (c *Core[S]) WithMCP[I any, L failures](m func(context.Context, I, Next) Result[L]) *S {
	return c.Ext.WithMCP(m)
}
func (c *Core[S]) Command[I, O any, L failures](f func(context.Context, I) (O, Result[L])) *Command[I, O] {
	return c.Ext.Command(f)
}
func (c *Core[S]) Resolver[I, V any, L failures](name string, f func(context.Context, I) (V, Result[L])) {
	c.Ext.Resolver(name, f)
}
func (c *Core[S]) Type[T any](schema Schema) { c.Ext.Type[T](schema) }
func (c *Core[S]) Rule[T any](name string, check func(v T, arg string) error) {
	c.Ext.Rule(name, check)
}
func (c *Core[S]) OnBuild(f func(*Info) error)             { c.Ext.OnBuild(f) }
func (c *Core[S]) OnOpenAPI(f func(*openapi.Document)) { c.Ext.OnOpenAPI(f) }

// ---- building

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

// Build checks everything. It opens nothing. After it, the app can't change.
func (c *Core[S]) Build() error {
	if c.n == nil {
		return errors.New("gowuwu: this app was not made by New")
	}
	if s := c.n.shared; !s.built {
		s.built = true
		s.buildErr = s.build()
	}
	return c.n.buildErr
}

// Channel builds the app and returns one of its channels. Channels use it.
func (c *Core[S]) Channel(_ channel.Key, name string) (Channel, error) {
	if err := c.Build(); err != nil {
		return nil, err
	}
	for _, ch := range c.n.channels {
		if ch.Name() == name {
			return ch, nil
		}
	}
	return nil, fmt.Errorf("gowuwu: the app has no channel %q", name)
}

func (s *shared) hasChannel(name string) bool {
	return slices.ContainsFunc(s.channels, func(x Channel) bool { return x != nil && x.Name() == name })
}

func (s *shared) build() error {
	errs := slices.Clone(s.errs)
	for _, n := range s.nodes {
		if !n.closed {
			errs = append(errs, fmt.Errorf("%s: this chain isn't closed: add Command or Branch", n.at))
		}
		for _, m := range n.middlewares {
			if m.channel != "" && !s.hasChannel(m.channel) {
				errs = append(errs, fmt.Errorf("%s: the app doesn't have the channel %s: pass it to New", m.at, strings.ToUpper(m.channel)))
			}
		}
	}
	for _, b := range s.branches {
		if !slices.ContainsFunc(s.nodes, func(n *node) bool { return n.parent == b }) {
			errs = append(errs, fmt.Errorf("%s: this branch has no commands", b.at))
			continue
		}
		for _, m := range b.parent.middlewares {
			if m.channel == "" || !s.hasChannel(m.channel) {
				continue
			}
			used := slices.ContainsFunc(s.cmds, func(c *Info) bool {
				return slices.Contains(c.n.above(), b) && c.Address(m.channel) != ""
			})
			if !used {
				ch := strings.ToUpper(m.channel)
				errs = append(errs, fmt.Errorf("%s: With%s is on a branch with no %s commands", m.at, ch, ch))
			}
		}
	}
	for k, r := range s.resolvers { // also the ones that nobody uses
		if err := (&plan{s: s}).resolver(k, r, nil); err != nil {
			errs = append(errs, err)
		}
	}
	places := map[string]string{}
	for _, c := range s.cmds {
		for _, m := range c.n.middlewares {
			if m.channel != "" && s.hasChannel(m.channel) && c.Address(m.channel) == "" {
				ch := strings.ToUpper(m.channel)
				errs = append(errs, fmt.Errorf("%s: With%s is on a command that isn't on %s", m.at, ch, ch))
			}
		}
		if err := c.plan(); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", c.At, err))
		}
		for ch := range c.n.address {
			place := ch + " " + c.Method(ch) + " " + c.Address(ch)
			if places[place] != "" {
				errs = append(errs, fmt.Errorf("%s: %s is already used at %s", c.At, place, places[place]))
			}
			places[place] = c.At
			if !s.hasChannel(ch) {
				errs = append(errs, fmt.Errorf("%s: the app doesn't have the channel %s: pass it to New", c.At, strings.ToUpper(ch)))
			}
		}
	}
	if err := errors.Join(errs...); err != nil {
		return err
	}
	for _, ch := range s.channels {
		b := &Built{s: s}
		for _, c := range s.cmds {
			if c.Address(ch.Name()) != "" {
				b.Commands = append(b.Commands, c)
			}
		}
		if err := ch.Attach(channel.Key{}, b); err != nil {
			errs = append(errs, err)
		}
	}
	if err := errors.Join(errs...); err != nil {
		return err
	}
	for _, f := range s.onBuild {
		for _, c := range s.cmds {
			if err := f(c); err != nil {
				errs = append(errs, fmt.Errorf("%s: %w", c.At, err))
			}
		}
	}
	return errors.Join(errs...)
}
