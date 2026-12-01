package gowuwu

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"runtime/debug"
	"slices"
	"strings"
	"sync"

	"github.com/gowuwu/gowuwu/internal/channel"
)

// Command is what closes a chain with Command. Its input and output keep their types.
type Command[I, O any] struct {
	info *Info
	run  func(context.Context, *source) (O, error)
}

// Call runs the command with its middleware. It is a normal function, so a queue can get
// create.Call without knowing gowuwu. A field with ext is always replaced by its resolver.
func (c *Command[I, O]) Call(ctx context.Context, in I) (out O, err error) {
	if !c.info.s.built {
		return out, fmt.Errorf("gowuwu: %s: Call needs Build first", c.info.At)
	}
	if c.info.s.buildErr != nil {
		return out, c.info.s.buildErr
	}
	return c.run(ctx, &source{own: reflect.ValueOf(in)})
}

// View is what one channel sees of a command: its normal inputs, outside values, and errors.
type View struct {
	Fields  []Field   // the normal inputs of the command, its middleware and its resolvers
	Outside []Outside // their headers, cookies and flags
	Errors  []*Error
	ext     []resolverKey
}

// UsesExt reports whether this view uses ext:"name" of type t.
func (v View) UsesExt(name string, t reflect.Type) bool {
	return slices.Contains(v.ext, resolverKey{name, t})
}

// Info is a command as channels see it.
type Info struct {
	At      string // file and line
	Doc     Doc
	In, Out reflect.Type
	views   map[string]View // by channel; "" is the base view (shared by all channels and Call)
	n       *node
	s       *shared
	failed  []Failure
	run     func(context.Context, *source) (any, error)
}

// For returns the inputs and errors of the command on one channel ("" for Call / base).
func (c *Info) For(ch string) View {
	if v, ok := c.views[ch]; ok {
		return v
	}
	return c.views[""]
}

// UsesExt reports whether the command uses ext:"name" of type t on every channel (and Call).
func (c *Info) UsesExt(name string, t reflect.Type) bool {
	return c.For("").UsesExt(name, t)
}

// Value returns metadata attached to the command or one of its branches with Set.
func (c *Info) Value(key any) (any, bool) {
	for n := c.n; n != nil; n = n.parent {
		if v, ok := n.meta[key]; ok {
			return v, true
		}
	}
	return nil, false
}

// Outside is a value that comes from a header, a cookie or a flag.
type Outside struct {
	Channel, Kind, Name string
	Field               Field
}

// Command closes the chain with any function that has this signature.
func (e *Ext[S]) Command[I, O any, L failures](f func(context.Context, I) (O, Result[L])) *Command[I, O] {
	var l L
	n := e.open().n
	info := &Info{At: n.caller(), Doc: n.doc, In: reflect.TypeFor[I](), Out: reflect.TypeFor[O](), n: n, s: n.shared, failed: l.list()}
	cmd := &Command[I, O]{info: info}
	if n.closed { // open has already reported it
		return cmd
	}
	n.closed = true
	if f == nil {
		n.fail("the command is nil")
	}
	for ch, a := range n.address {
		if !addresses[ch].MatchString(a) {
			example := map[string]string{"http": `"POST /todos"`, "cli": `"todo create"`, "mcp": `"todo_create"`}[ch]
			n.fail("%s(%q) isn't an address such as %s", strings.ToUpper(ch), a, example)
		}
	}
	cmd.run = func(ctx context.Context, src *source) (out O, err error) {
		ctx = context.WithValue(ctx, currentKey{}, Running{src.channel, info})
		c := &call{s: n.shared, src: src, made: map[resolverKey]func() (reflect.Value, error){}}
		next := safe(func(ctx context.Context) (err error) {
			var in I
			if err := c.fill(ctx, &in); err != nil {
				return err
			}
			// Not "out, err = f(ctx, in)": see the Go bug in IDEADX-0.3.md
			o, failed := f(ctx, in)
			out = o
			return failed
		})
		for x := n; x != nil; x = x.parent {
			for _, m := range slices.Backward(x.middlewares) {
				if m.channel != "" && m.channel != src.channel {
					continue
				}
				inner := next
				next = safe(func(ctx context.Context) error { return m.run(ctx, c, inner) })
			}
		}
		if err := next(ctx); err != nil {
			var none O
			return none, err
		}
		return out, nil
	}
	info.run = func(ctx context.Context, src *source) (any, error) { return cmd.run(ctx, src) }
	n.cmds = append(n.cmds, info)
	return cmd
}

// safe turns a panic into an error before the middleware above sees it.
func safe(f Next) Next {
	return func(ctx context.Context) (err error) {
		defer func() {
			if r := recover(); r != nil {
				err = fmt.Errorf("panic: %v\n%s", r, debug.Stack())
			}
		}()
		return f(ctx)
	}
}

// Run is how a channel runs a command. Its errors are *Error, or come from the request.
func (c *Info) Run(_ channel.Key, ctx context.Context, ch string, req channel.Request) (any, error) {
	out, err := c.run(ctx, &source{channel: ch, req: req})
	if err != nil {
		return nil, c.public(context.WithValue(ctx, currentKey{}, Running{ch, c}), err)
	}
	return out, nil
}

// Method is the HTTP method.
func (c *Info) Method(ch string) string {
	if ch != "http" {
		return ""
	}
	method, _, _ := strings.Cut(c.n.address[ch], " ")
	return method
}

// Address joins the prefixes of the branches and the address of the command. It is "" if the
// command isn't on this channel: a prefix alone connects nothing.
func (c *Info) Address(ch string) string {
	own, ok := c.n.address[ch]
	if !ok {
		return ""
	}
	if ch == "http" {
		_, own, _ = strings.Cut(own, " ")
	}
	parts := []string{own}
	for n := c.n.parent; n != nil; n = n.parent {
		if a := n.address[ch]; a != "" {
			parts = append(parts, a)
		}
	}
	slices.Reverse(parts)
	return strings.Join(parts, joins[ch])
}

// String is for logs.
func (c *Info) String() string {
	for _, ch := range []string{"http", "cli", "mcp"} {
		if a := c.Address(ch); a != "" {
			return strings.TrimSpace(c.Method(ch) + " " + a)
		}
	}
	return c.At
}

type currentKey struct{}

// Running is the call that is running. Channel is "" for Call.
type Running struct {
	Channel string
	Command *Info
}

// Current says which command is running, and on which channel.
func Current(ctx context.Context) Running {
	c, _ := ctx.Value(currentKey{}).(Running)
	return c
}

// ---- one call

type call struct {
	s    *shared
	src  *source
	mu   sync.Mutex
	made map[resolverKey]func() (reflect.Value, error)
}

// resolve runs a resolver once, and keeps its error too. If another goroutine is running it,
// it waits: Build has already excluded resolvers that need each other.
func (c *call) resolve(ctx context.Context, k resolverKey) (reflect.Value, error) {
	c.mu.Lock()
	get := c.made[k]
	if get == nil {
		get = sync.OnceValues(func() (reflect.Value, error) { return c.s.resolvers[k].run(ctx, c) })
		c.made[k] = get
	}
	c.mu.Unlock()
	return get()
}

// fill makes an input. The resolvers run first, so 401 comes before 400. Their values are
// written last, so nothing can replace them.
func (c *call) fill(ctx context.Context, in any) error {
	v := reflect.ValueOf(in).Elem()
	fields := inputInfo(v.Type()).fields
	values := map[int]reflect.Value{}
	for i, f := range fields {
		if !f.isExt {
			continue
		}
		value, err := c.resolve(ctx, resolverKey{f.ext, f.Type})
		if err != nil {
			return err
		}
		values[i] = value
	}
	write := func() {
		for i, value := range values {
			v.FieldByIndex(fields[i].index).Set(value)
		}
	}
	if err := c.src.decode(ctx, v, fields); err != nil {
		return err
	}
	write()
	if err := prepare(ctx, in); err != nil {
		return err
	}
	write()
	return c.s.validate(c.src.channel, in, fields)
}

// ---- checks

// plan adds up the inputs and errors of everything that a command uses on one channel.
type plan struct {
	s       *shared
	fields  []Field
	outside []Outside
	errs    []*Error
	ext     []resolverKey
}

func (c *Info) plan() error {
	c.views = map[string]View{}
	base, err := c.planFor("")
	c.views[""] = base
	errs := []error{err, outputInfo(c.Out).err}
	if err != nil {
		return errors.Join(errs...)
	}
	for ch := range c.n.address {
		if !c.hasChannelMiddleware(ch) {
			c.views[ch] = base
			continue
		}
		v, err := c.planFor(ch)
		c.views[ch] = v
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

func (c *Info) hasChannelMiddleware(ch string) bool {
	for n := c.n; n != nil; n = n.parent {
		if slices.ContainsFunc(n.middlewares, func(m *middleware) bool { return m.channel == ch }) {
			return true
		}
	}
	return false
}

func (c *Info) planFor(ch string) (View, error) {
	p := &plan{s: c.s}
	var errs []error
	for _, n := range c.n.above() {
		for _, m := range n.middlewares {
			if m.channel != "" && m.channel != ch {
				continue
			}
			errs = append(errs, p.input(m.in, nil, false), p.declare(m.errs))
		}
	}
	errs = append(errs, p.input(c.In, nil, true), p.declare(c.failed))
	return View{Fields: p.fields, Outside: p.outside, Errors: p.errs, ext: p.ext}, errors.Join(errs...)
}

// above lists the app first, and n last.
func (n *node) above() (out []*node) {
	for ; n != nil; n = n.parent {
		out = append(out, n)
	}
	slices.Reverse(out)
	return out
}

func (p *plan) declare(failures []Failure) error {
	var errs []error
	for _, f := range failures {
		e, err := declare(f)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		i := slices.IndexFunc(p.errs, func(x *Error) bool { return x.Code == e.Code })
		if i < 0 {
			p.errs = append(p.errs, e)
		} else if a, b := reflect.TypeOf(p.errs[i].Data), reflect.TypeOf(e.Data); a != b {
			errs = append(errs, fmt.Errorf("%v and %v have the same code %q", a, b, e.Code))
		}
	}
	return errors.Join(errs...)
}

func (p *plan) resolver(k resolverKey, r *resolver, path []resolverKey) error {
	if slices.Contains(path, k) {
		var names []string
		for _, x := range append(path, k) {
			names = append(names, x.t.String())
		}
		return fmt.Errorf("these resolvers need each other: %s", strings.Join(names, " -> "))
	}
	return errors.Join(p.input(r.in, append(slices.Clone(path), k), false), p.declare(r.errs))
}

// input adds an input. own is true for the one of the command.
func (p *plan) input(t reflect.Type, path []resolverKey, own bool) error {
	info := inputInfo(t)
	errs := []error{info.err}
	for _, f := range info.fields {
		if f.isExt {
			k := resolverKey{f.ext, f.Type}
			if r := p.s.resolvers[k]; r != nil {
				if !slices.Contains(p.ext, k) {
					p.ext = append(p.ext, k)
				}
				errs = append(errs, p.resolver(k, r, path))
			} else {
				errs = append(errs, fmt.Errorf("%v: no extension gives ext:%q of type %v", t, f.ext, f.Type))
			}
			continue
		}
		errs = append(errs, p.s.nested(t, f.Type, map[reflect.Type]bool{}), p.s.checkRules(t, f))
		if !own && f.Name != "" && channel.IsOutside(f.Tag) {
			errs = append(errs, fmt.Errorf("%v.%s: in a middleware or a resolver, a header, a cookie or a flag can't have json too: a message or a model could set it", t, f.Name))
		}
		for _, ch := range channel.Names {
			if kind, name, ok := channel.Tag(f.Tag, ch); ok && (kind == "header" || kind == "cookie" || kind == "flag") {
				o := Outside{ch, kind, name, f}
				i := slices.IndexFunc(p.outside, func(x Outside) bool {
					return x.Channel == ch && x.Kind == kind && strings.EqualFold(x.Name, name)
				})
				if i < 0 {
					p.outside = append(p.outside, o)
				} else if f.Required {
					p.outside[i].Field.Required = true
				}
			}
		}
		if f.Name == "" {
			continue
		}
		i := slices.IndexFunc(p.fields, func(x Field) bool { return strings.EqualFold(x.Name, f.Name) })
		if i < 0 {
			p.fields = append(p.fields, f)
			continue
		}
		old := &p.fields[i]
		for _, ch := range channel.Names {
			a, _ := old.Tag.Lookup(ch)
			b, _ := f.Tag.Lookup(ch)
			if old.Name != f.Name || old.Type != f.Type || a != b {
				errs = append(errs, fmt.Errorf("%v.%s is also in another input, with another type, name or source", t, f.Name))
				break
			}
		}
		old.Required = old.Required || f.Required
		for _, r := range f.rules {
			if !slices.Contains(old.rules, r) {
				old.rules = append(slices.Clone(old.rules), r)
			}
		}
	}
	return errors.Join(errs...)
}
