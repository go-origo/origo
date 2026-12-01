// Package gowuwu runs commands. It knows the names of its channels, but not how they work:
// HTTP, CLI, MCP and cron are extensions.
package gowuwu

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"

	"github.com/gowuwu/gowuwu/internal/channel"
)

// Core is embedded by every App type. The same type is used for the whole app, for each
// branch and for each command, so they all have the same methods.
type Core[S any] struct{ Ext[S] }

// App is ready to use, without methods from extensions. Extensions that only need the core use it.
type App struct{ Core[App] }

// New creates an app without chain methods from extensions.
func New(configs ...any) *App { return NewApp[App](configs...) }

func (a *Core[S]) base() *Core[S] { return a }

// Setup is here only to hide itself: Go makes it ambiguous once an extension is embedded.
func (a *Core[S]) Setup(*App) {}

// AppType is *S, where S embeds Core[S].
type AppType[S any] interface {
	*S
	base() *Core[S]
}

// NewApp creates an app from the user's App type and installs the extensions it embeds.
func NewApp[S any, P AppType[S]](configs ...any) *S {
	n := &node{core: &core{
		installed: map[string]bool{},
		configs:   map[reflect.Type]any{},
		added:     map[string][]*Command{},
		places:    map[string]*Command{},
	}}
	n.core.root = n
	unused := map[reflect.Type]bool{}
	for _, c := range configs {
		t := reflect.TypeOf(c)
		switch {
		case t == nil:
			n.fail("%s: a config is nil", n.core.caller())
		case unused[t]:
			n.fail("%s: %v is passed twice", n.core.caller(), t)
		default:
			n.core.configs[t], unused[t] = c, true
		}
	}
	n.core.unused = unused
	self := spawn[S](n)
	v := reflect.ValueOf(self).Elem()
	type extender interface{ Setup(*App) }
	var exts []extender
	for i := range v.NumField() {
		f := v.Type().Field(i)
		if err := checkMixin(v.Type(), f); err != nil {
			n.fail("%w", err)
			continue
		}
		if !f.Anonymous || !f.IsExported() {
			continue
		}
		p := v.Field(i).Addr().Interface()
		b, ok := p.(binder)
		if !ok {
			continue
		}
		if err := b.bind(self, n); err != nil {
			n.fail("%v.%s %w", v.Type(), f.Name, err)
			continue
		}
		for t := range unused {
			if t.PkgPath() == f.Type.PkgPath() {
				delete(unused, t)
			}
		}
		_, own := p.(interface{ base() *Core[S] })
		e, extends := p.(extender)
		if !own && !extends && !hasValues(f.Type) && !hasChain(f.Type, v.Type()) {
			n.fail("%v is not an extension: its author must add Setup(*gowuwu.App) or a method", f.Type)
			continue
		}
		n.core.installed[mixinName(f.Type)] = true
		if !own && extends {
			exts = append(exts, e)
		}
	}
	for _, e := range exts { // all are installed before the first one runs
		e.Setup(spawn[App](n))
	}
	return self
}

// as shows a place as another App type. It is nil if the app lacks an extension that S embeds.
func as[S any, P AppType[S]](n *node) (self *S) {
	at := n.core.caller()
	self = spawn[S](n)
	for f := range reflect.TypeFor[S]().Fields() {
		if f.Anonymous && reflect.PointerTo(f.Type).Implements(binderT) && !n.core.installed[mixinName(f.Type)] {
			n.fail("%s: this extension uses %v, which needs %s: add it to your App type", at, reflect.TypeFor[S](), shortName(f.Type))
			self = nil
		}
	}
	return self
}

func mixinName(t reflect.Type) string {
	name, _, _ := strings.Cut(t.Name(), "[")
	return funcPrefix(t.PkgPath()) + "(*" + name + "["
}

func shortName(t reflect.Type) string {
	name, _, _ := strings.Cut(t.Name(), "[")
	return filepath.Base(t.PkgPath()) + "." + name
}

// ---- what extension authors embed -----------------------------------------

// Ext connects an extension's chain methods to the user's App type.
type Ext[S any] struct {
	self *S
	node *node
	call *Call // only in c.Ext()
}

type binder interface {
	bind(any, *node) error
	bindCall(*Call)
}

func (e *Ext[S]) bind(self any, n *node) error {
	s, ok := self.(*S)
	if !ok {
		return fmt.Errorf("is made for %v: write [%s]", reflect.TypeFor[S](), reflect.TypeOf(self).Elem().Name())
	}
	e.self, e.node = s, n
	return nil
}

func (e *Ext[S]) made() *node {
	if e.node == nil {
		panic(fmt.Sprintf("gowuwu: this %v was not made by NewApp, Branch or Add: chain methods don't work inside a command", reflect.TypeFor[S]()))
	}
	return e.node
}

func (e *Ext[S]) open() *node {
	n := e.made()
	if k := n.core; k.state.Load() != open {
		panic("gowuwu: " + k.caller() + ": the app was built at " + k.builtAt + ", so it can't change")
	}
	return n
}

// Set stores a setting for everything below. The nearest one of each type wins.
func (e *Ext[S]) Set(v any) *S {
	n := e.open()
	for _, old := range n.settings {
		if !old.many && reflect.TypeOf(old.v) == reflect.TypeOf(v) {
			n.fail("%s: %s can't be used here, because %s already sets it at %s: keep one",
				n.core.caller(), n.core.method(), old.by, old.at)
			return e.self
		}
	}
	n.settings = append(n.settings, setting{v, false, n.core.method(), n.core.caller()})
	return e.self
}

// SetCommand is Set for settings that make sense only on one command.
func (e *Ext[S]) SetCommand(v any) *S {
	if n := e.open(); n.cmd == nil {
		n.fail("%s: %s must be called on a command, after Add", n.core.caller(), n.core.method())
		return e.self
	}
	return e.Set(v)
}

// SetApp is Set for settings that make sense only on the whole app.
func (e *Ext[S]) SetApp(v any) *S {
	if n := e.open(); n != n.core.root {
		n.fail("%s: %s must be called on the app", n.core.caller(), n.core.method())
		return e.self
	}
	return e.Set(v)
}

// Append stores a setting that adds up: All returns every one, outermost first.
func (e *Ext[S]) Append(v any) *S {
	n := e.open()
	n.settings = append(n.settings, setting{v, true, n.core.method(), n.core.caller()})
	return e.self
}

// Find returns the nearest setting of type T, starting here.
func (e *Ext[S]) Find[T any]() (T, bool) { return find[T](e.made()) }

// All returns every setting of type T that applies here, outermost first.
func (e *Ext[S]) All[T any]() []T { return all[T](e.made()) }

// Endpoint adds code that isn't a command, such as a net/http handler. Only channels can use
// it. Every rule above applies to it, only this channel can run it, and it can start commands.
// Their rules read the same headers and cookies if Call starts them. name runs before every Each.
func (e *Ext[S]) Endpoint(k channel.Key, name func(*Command) string, run func(ctx context.Context) error) *App {
	g := e.Here().addFn(func(c *Ctx[NoInput]) (NoOutput, error) {
		return nil, run(&Call{ctx: c, state: c.state, try: c.try, endpoint: true})
	})
	if cmd := g.node.cmd; cmd != nil {
		cmd.only, cmd.nameIt = Channel(k.ID()), name
		g.node.connect(k)
	}
	return g
}

// Here is this place as an extension sees it, with everything an app can do.
func (e *Ext[S]) Here() *App { return spawn[App](e.made()) }

// At shows a place made from Here with the user's own methods.
func (e *Ext[S]) At(a *App) *S { return spawn[S](a.made()) }

// IsApp reports whether this is the whole app, and IsCommand whether it is one command.
func (e *Ext[S]) IsApp() bool     { return e.made() == e.node.core.root }
func (e *Ext[S]) IsCommand() bool { return e.made().cmd != nil }

// Fail stops Build, with the user's line and the name of the method they called.
func (e *Ext[S]) Fail(text string) *S {
	n := e.open()
	n.fail("%s: %s %s", n.core.caller(), n.core.method(), text)
	return e.self
}

func find[T any](from *node) (v T, ok bool) {
	for n := range from.up {
		for _, s := range slices.Backward(n.settings) {
			if v, ok = s.v.(T); ok {
				return
			}
		}
	}
	return
}

func all[T any](from *node) (out []T) {
	for _, n := range slices.Backward(slices.Collect(from.up)) {
		for _, s := range n.settings {
			if v, ok := s.v.(T); ok {
				out = append(out, v)
			}
		}
	}
	return
}

func spawn[S any](n *node) *S {
	self := new(S)
	v := reflect.ValueOf(self).Elem()
	for i := range v.NumField() {
		if f := v.Type().Field(i); f.Anonymous && f.IsExported() && checkMixin(v.Type(), f) == nil {
			if b, ok := v.Field(i).Addr().Interface().(binder); ok {
				_ = b.bind(self, n)
			}
		}
	}
	return self
}

var binderT = reflect.TypeFor[binder]()

func checkMixin(app reflect.Type, f reflect.StructField) error {
	if !f.Anonymous {
		return fmt.Errorf("%v.%s would be empty in groups and commands: %v can only embed extensions", app, f.Name, app)
	}
	if f.Type.Kind() == reflect.Pointer && f.Type.Implements(binderT) {
		return fmt.Errorf("%v embeds %v: remove the *", app, f.Type)
	}
	if f.Type.Kind() != reflect.Struct {
		return nil
	}
	direct, has := f.Type.FieldByName("Ext")
	isMixin := reflect.PointerTo(f.Type).Implements(binderT) && has && len(direct.Index) == 1
	if isMixin && f.Type.NumField() > 1 {
		return fmt.Errorf("%v has fields of its own, which would be empty in groups and commands: use Set", f.Type)
	}
	if isMixin && f.Type.PkgPath() != pkgPath {
		for m := range f.Type.Methods() {
			if m.Type.NumOut() == 1 && m.Type.Out(0) == reflect.PointerTo(app) {
				return fmt.Errorf("%v.%s would also compile on c.Ext(): its receiver must be a pointer", f.Type, m.Name)
			}
		}
	}
	if isMixin && !f.IsExported() {
		return fmt.Errorf("%v embeds %v as %q: use an exported name", app, f.Type, f.Name)
	}
	if !isMixin {
		for g := range f.Type.Fields() {
			if g.Anonymous && g.Type.Kind() == reflect.Struct && reflect.PointerTo(g.Type).Implements(binderT) {
				return fmt.Errorf("%v embeds %v inside %s: embed it directly in %v", app, g.Type, f.Name, app)
			}
		}
	}
	return nil
}

// ---- the tree -------------------------------------------------------------

const (
	open int32 = iota
	building
	planning  // the commands are final, and channels are planning them
	finishing // the commands are final, and Ready hooks are running
	built
)

type core struct {
	configs   map[reflect.Type]any // given to NewApp
	inits     []func(context.Context) (func(context.Context) error, error)
	unused    map[reflect.Type]bool // configs that no extension has read yet
	root      *node
	nodes     []*node // one per command
	errs      []error
	installed map[string]bool       // function name prefixes of the extensions in App
	added     map[string][]*Command // by the key of their method
	places    map[string]*Command   // by channel and address
	plans     []plan
	help      func(args []string) bool
	cmds      []*Command
	ready     []scoped
	starts    []scoped
	mains     []scoped
	state     atomic.Int32
	err       error
	builtAt   string
}

type scoped struct {
	n     *node
	ready func() error
	start func(context.Context) error
	main  func(context.Context, []string) (bool, error)
}

type setting struct {
	v      any
	many   bool
	by, at string
}

type node struct {
	core     *core
	parent   *node
	settings []setting
	each     []func(*Command) error
	rules    []ruleInfo
	on       map[Channel]bool // of this command
	cmd      *Command
}

func (n *node) child() *node { return &node{core: n.core, parent: n} }

// up visits n and everything above it, nearest first.
func (n *node) up(yield func(*node) bool) {
	for ; n != nil && yield(n); n = n.parent {
	}
}

func (n *node) below(top *node) bool {
	for m := range n.up {
		if m == top {
			return true
		}
	}
	return false
}

func (n *node) fail(format string, args ...any) {
	n.core.errs = append(n.core.errs, fmt.Errorf(format, args...))
}

func (n *node) parentIsCommand(what string) bool {
	if p := n.parent; p != nil && p.cmd != nil {
		n.fail("%s: %s the command added at %s: use a branch instead", n.core.caller(), what, p.cmd.At)
		return true
	}
	return false
}

var (
	pkgPath = reflect.TypeFor[core]().PkgPath()
	pkg     = funcPrefix(pkgPath)
)

// funcPrefix is how Go starts the names of the functions in a package. It escapes the dots
// in the last part of the path.
func funcPrefix(path string) string {
	i := strings.LastIndexByte(path, '/') + 1
	return path[:i] + strings.ReplaceAll(path[i:], ".", "%2e") + "."
}

// caller is the first line outside the framework and outside extension methods.
func (k *core) caller() string { at, _ := k.frames(); return at }

// method is the chain method that the user called on that line.
func (k *core) method() string { _, name := k.frames(); return name }

func (k *core) frames() (at, method string) {
	pcs := make([]uintptr, 32)
	frames := runtime.CallersFrames(pcs[:runtime.Callers(2, pcs)])
next:
	for {
		f, more := frames.Next()
		if !more {
			return "?", method
		}
		if f.File == "<autogenerated>" {
			continue
		}
		inside := strings.HasPrefix(f.Function, pkg)
		for p := range k.installed {
			inside = inside || strings.HasPrefix(f.Function, p)
		}
		if inside {
			name := strings.TrimSuffix(f.Function, "[...]")
			method = name[strings.LastIndexByte(name, '.')+1:]
			continue next
		}
		return fmt.Sprintf("%s:%d", filepath.Base(f.File), f.Line), method
	}
}

// ---- what users call ------------------------------------------------------

func (a *Core[S]) addFn[A AnyApp, I, O any](cmd func(*AppCtx[A, I]) (O, error)) *S {
	n := a.open().child()
	if !n.parentIsCommand("a command was added to") {
		n.cmd = newCommand(n, cmd)
		n.core.nodes = append(n.core.nodes, n)
	}
	return spawn[S](n)
}

// Branch makes a branch of the same app. It follows every rule above it. What is set on it
// applies only there.
func (a *Core[S]) Branch() *S {
	n := a.open().child()
	n.parentIsCommand("Branch was called on")
	return spawn[S](n)
}

// Each runs f at Build for every command below. Channels plan their paths, parameters and
// documents after every Each, so f can still change the name or add a rule with Wrap.
func (a *Core[S]) Each(f func(*Command) error) *S {
	n := a.open()
	n.each = append(n.each, f)
	return a.self
}

// Ready runs f once, at the end of Build, when every command is final. It can still
// stop the app with an error, and it can call Start.
func (a *Core[S]) Ready(f func() error) *S {
	n := a.open()
	n.core.ready = append(n.core.ready, scoped{n: n, ready: f})
	return a.self
}

// Init runs f before the app starts, also for one CLI command. stop runs at the end, in
// reverse order.
func (a *Core[S]) Init(f func(ctx context.Context) (stop func(context.Context) error, err error)) *S {
	n := a.open()
	n.core.inits = append(n.core.inits, f)
	return a.self
}

// Start runs f while the app runs. f must stop with ctx.
func (a *Core[S]) Start(f func(ctx context.Context) error) *S {
	n := a.made()
	if n.core.state.Load() == built {
		a.open() // panics
	}
	n.core.starts = append(n.core.starts, scoped{n: n, start: f})
	return a.self
}

// Main lets f handle the program's arguments. It also gets no arguments when there is
// nothing to start. It returns false to leave the arguments to others.
func (a *Core[S]) Main(f func(ctx context.Context, args []string) (bool, error)) *S {
	n := a.open()
	n.core.mains = append(n.core.mains, scoped{n: n, main: f})
	return a.self
}

func (a *Core[S]) onCommand(f func(*Command)) *S {
	if n := a.open(); n.cmd != nil {
		f(n.cmd)
	} else {
		n.fail("%s: %s must be called on a command, after Add", n.core.caller(), n.core.method())
	}
	return a.self
}

// Name replaces the name taken from the Go method.
func (a *Core[S]) Name(name string) *S {
	return a.onCommand(func(c *Command) { c.Name = name })
}

// Doc describes the command, for every channel that shows a description.
func (a *Core[S]) Doc(text string) *S {
	return a.onCommand(func(c *Command) { c.Doc = text })
}

// Commands lists the finished commands below. It is empty before Build.
func (a *Core[S]) Commands() []*Command {
	n := a.made()
	if n.core.state.Load() < finishing {
		return nil
	}
	return n.core.below(n)
}

func (k *core) below(top *node) (out []*Command) {
	for _, c := range k.cmds {
		if c.node.below(top) {
			out = append(out, c)
		}
	}
	return
}

// Build checks the whole app and freezes it. It starts nothing. Run and the channels call it
// too. No command can run before it.
func (a *Core[S]) Build() error { return a.made().core.build() }

var errNotBuilt = errors.New("gowuwu: commands can't run until Build has finished: call it after the last line of setup (Run and the channels' handlers do it too)")

func (k *core) build() error {
	if k.state.CompareAndSwap(open, building) {
		k.builtAt = k.caller()
		k.err = k.check() // after a panic the app stays unbuilt, so nothing can run
		k.state.Store(built)
	}
	return k.usable()
}

func (k *core) usable() error {
	if k.state.Load() != built {
		return errNotBuilt
	}
	return k.err
}

func (k *core) check() error {
	names := map[string]*Command{}
	for _, n := range k.nodes {
		n.cmd.resolve()
	}
	for _, n := range k.nodes {
		n.cmd.extend()
	}
	for _, n := range k.nodes {
		c := n.cmd
		if c.Name == "" {
			n.fail("%v: this has no name: add .Name(\"...\")", c)
		} else if other := names[c.Name]; other != nil {
			n.fail("%v and %v are both called %q: add .Name(\"...\") to one", other, c, c.Name)
		}
		names[c.Name] = c
		for ch := range n.on {
			if c.only != 0 && c.only != ch {
				n.fail("%v can only run on %v, but it is also connected to %v", c, c.only, ch)
			}
		}
	}
	if len(k.errs) > 0 {
		return errors.Join(k.errs...)
	}
	k.state.Store(planning)
	for _, p := range k.plans {
		for _, n := range k.nodes {
			if !n.below(p.n) || !n.cmd.Exposed(p.on) {
				continue
			}
			if err := p.f(n.cmd); err != nil {
				n.fail("%v: %w", n.cmd, err)
			}
		}
	}
	if len(k.errs) > 0 {
		return errors.Join(k.errs...)
	}
	k.state.Store(finishing)
	for _, n := range k.nodes {
		k.cmds = append(k.cmds, n.cmd)
	}
	for t := range k.unused {
		k.errs = append(k.errs, fmt.Errorf("nothing uses the config %v: add its extension or remove it", t))
	}
	for _, r := range k.ready {
		if err := r.ready(); err != nil {
			k.errs = append(k.errs, err)
		}
	}
	return errors.Join(k.errs...)
}
