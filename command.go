package gowuwu

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"reflect"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"unicode"

	"github.com/gowuwu/gowuwu/internal/channel"
)

// Command is a registered operation with a typed input and output.
type Command[I, O any] struct {
	info *Info
	run  func(context.Context, source, View) (O, error)
}

// Info returns the registered command's metadata.
func (c *Command[I, O]) Info() *Info { return c.info }

// Call runs the command after a successful Build. It preserves the original
// error and replaces ext fields with their resolved values.
func (c *Command[I, O]) Call(ctx context.Context, in I) (out O, err error) {
	if !c.info.s.done.Load() {
		return out, fmt.Errorf("gowuwu: %s: Call needs Build first", c.info.At)
	}
	if err := c.info.s.buildErr; err != nil {
		return out, err
	}
	return c.run(ctx, source{own: reflect.ValueOf(in)}, c.info.views[""])
}

// View describes the inputs and errors visible to one channel.
type View struct {
	Fields  []Field
	Outside []Outside
	Errors  []*Error
	ext     []resolverKey
	errMap  map[reflect.Type]*Error
	mws     []*middleware
	nexts   []Next
	copies  map[reflect.Type][]fieldCopy
}

// UsesExt reports whether a resolver is used by this view.
func (v View) UsesExt(name string, t reflect.Type) bool {
	return slices.Contains(v.ext, resolverKey{name, t})
}

// Info describes a registered command.
type Info struct {
	At      string
	Doc     Doc
	In, Out reflect.Type
	views   map[string]View
	n       *node
	s       *shared
	input   *inputPlan
	output  *Output
	failed  []Failure
	run     func(context.Context, source, View) (any, error)
}

// For returns a copy of the view for a channel. An empty name selects Call.
func (c *Info) For(ch string) (View, bool) {
	v, ok := c.views[ch]
	if !ok {
		return View{}, false
	}
	v.Fields = slices.Clone(v.Fields)
	v.Outside = slices.Clone(v.Outside)
	v.Errors = slices.Clone(v.Errors)
	for i, e := range v.Errors {
		copy := *e
		v.Errors[i] = &copy
	}
	v.ext = slices.Clone(v.ext)
	return v, true
}

// Views yields the base view followed by each exposed channel view.
func (c *Info) Views() iter.Seq2[string, View] {
	return func(yield func(string, View) bool) {
		if v, ok := c.For(""); ok && !yield("", v) {
			return
		}
		for _, ch := range channel.Names {
			if v, ok := c.For(ch); ok && !yield(ch, v) {
				return
			}
		}
	}
}

// UsesExt reports whether the base view uses the given resolver.
func (c *Info) UsesExt(name string, t reflect.Type) bool {
	return c.views[""].UsesExt(name, t)
}

// Value retrieves metadata from the command or its nearest enclosing branch.
func (c *Info) Value(key any) (any, bool) {
	if key == nil || !reflect.ValueOf(key).Comparable() {
		return nil, false
	}
	for n := c.n; n != nil; n = n.parent {
		if v, ok := n.meta[key]; ok {
			return v, true
		}
	}
	return nil, false
}

// Outside describes a value supplied as a header, cookie or flag.
type Outside struct {
	Channel, Kind, Name string
	Field               Field
}

// Command closes the chain with a function whose input and output remain typed.
func (e *Ext[S]) Command[I, O any, L failures](f func(context.Context, I) (O, Result[L])) *Command[I, O] {
	var l L
	n := e.open().n
	info := &Info{At: n.caller(), Doc: n.doc, In: reflect.TypeFor[I](), Out: reflect.TypeFor[O](), n: n, s: n.shared, failed: l.list()}
	cmd := &Command[I, O]{info: info}
	if n.closed {
		return cmd
	}
	n.closed = true
	if f == nil {
		n.fail("the command is nil")
		return cmd
	}
	for _, ch := range channel.Names {
		if a, ok := n.address[ch]; ok && !addresses[ch].MatchString(a) {
			example := map[string]string{"http": `"POST /todos"`, "cli": `"todo create"`, "mcp": `"todo_create"`}[ch]
			n.fail("%s(%q) isn't an address such as %s", strings.ToUpper(ch), a, example)
		}
	}
	execute := func(ctx context.Context, c *call) (O, error) {
		var in I
		if err := c.fill(ctx, &in, info.input); err != nil {
			var zero O
			return zero, err
		}
		if ctx.Value(givenKey{}) != nil {
			ctx = context.WithValue(ctx, givenKey{}, nil)
		}
		// The local assignment preserves the interface identity on Go 1.27.4.
		out, failed := f(ctx, in)
		return out, failed
	}
	cmd.run = func(ctx context.Context, src source, v View) (out O, err error) {
		ctx = context.WithValue(ctx, currentKey{}, Running{src.channel, info})
		if len(v.mws) == 0 && len(info.s.resolverList) == 0 {
			defer recoverCall(&err)
			out, err = execute(ctx, &call{src: src, copies: v.copies})
			if err != nil {
				var zero O
				out = zero
			}
			return out, err
		}
		c := &call{src: src, copies: v.copies, mws: v.mws, nexts: v.nexts}
		if n := len(info.s.resolverList) - len(c.slots); n > 0 {
			c.extraSlots = make([]resolverSlot, n)
		}
		if n := len(c.mws) - len(c.stepActive); n > 0 {
			c.extraActive = make([]atomic.Bool, n)
		}
		c.execute = func(ctx context.Context) error {
			var failed error
			out, failed = execute(ctx, c)
			return failed
		}
		if err := c.step(ctx, 0); err != nil {
			var zero O
			return zero, err
		}
		if !c.cmdCompleted {
			var zero O
			return zero, errors.New("gowuwu: middleware returned success without completing the command")
		}
		return out, nil
	}
	info.run = func(ctx context.Context, src source, v View) (any, error) { return cmd.run(ctx, src, v) }
	n.cmds = append(n.cmds, info)
	return cmd
}

func recoverCall(err *error) {
	if p := recover(); p != nil {
		*err = panicError(p)
	}
}

func panicError(value any) error {
	return fmt.Errorf("panic: %v\n%s", value, debug.Stack())
}

// Run invokes a command through one of its channels and translates its error.
func (c *Info) Run(_ channel.Key, ctx context.Context, ch string, req channel.Request) (any, error) {
	if !c.s.done.Load() || c.s.buildErr != nil {
		return nil, Internal
	}
	v, ok := c.views[ch]
	if !ok || ch == "" {
		return nil, Internal
	}
	out, err := c.run(ctx, source{channel: ch, req: req}, v)
	if err != nil {
		ctx = context.WithValue(ctx, currentKey{}, Running{ch, c})
		return nil, c.public(ctx, err)
	}
	return out, nil
}

// Method returns the method for an HTTP command.
func (c *Info) Method(ch string) string {
	if ch != "http" {
		return ""
	}
	method, _, _ := strings.Cut(c.n.address[ch], " ")
	return method
}

// Address returns the command address, including any branch prefixes.
func (c *Info) Address(ch string) string {
	own, ok := c.n.address[ch]
	if !ok {
		return ""
	}
	if ch == "http" {
		_, own, _ = strings.Cut(own, " ")
	}
	if own == "" || c.n.parent == nil {
		return own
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

// String identifies a command by an address or by its registration location.
func (c *Info) String() string {
	for _, ch := range channel.Names {
		if a := c.Address(ch); a != "" {
			return strings.TrimSpace(c.Method(ch) + " " + a)
		}
	}
	return c.At
}

type currentKey struct{}

// Running identifies the command and channel associated with a context.
type Running struct {
	Channel string
	Command *Info
}

// Current returns the invocation associated with ctx, if any.
func Current(ctx context.Context) Running {
	c, _ := ctx.Value(currentKey{}).(Running)
	return c
}

type resolverSlot struct {
	mu   sync.Mutex
	done bool
	val  reflect.Value
	err  error
}

type call struct {
	src          source
	copies       map[reflect.Type][]fieldCopy
	slots        [4]resolverSlot
	extraSlots   []resolverSlot
	mws          []*middleware
	nexts        []Next
	stepActive   [8]atomic.Bool
	extraActive  []atomic.Bool
	execute      Next
	cmdCompleted bool
}

func (c *call) resolve(ctx context.Context, r *resolver) (reflect.Value, error) {
	var slot *resolverSlot
	if r.slot < len(c.slots) {
		slot = &c.slots[r.slot]
	} else {
		slot = &c.extraSlots[r.slot-len(c.slots)]
	}
	slot.mu.Lock()
	defer slot.mu.Unlock()
	if !slot.done {
		func() {
			defer recoverCall(&slot.err)
			slot.val, slot.err = r.run(ctx, c)
		}()
		slot.done = true
	}
	return slot.val, slot.err
}

type stepKey struct{}

// stepFrame identifies the Next owner even while deeper middleware is running.
// Its lock also synchronizes with an in-flight Next when the owner returns.
type stepFrame struct {
	context.Context
	call   *call
	index  int
	mu     sync.Mutex
	closed bool
}

func (f *stepFrame) Value(key any) any {
	if _, ok := key.(stepKey); ok {
		return f
	}
	return f.Context.Value(key)
}

func nextAt(index int) Next {
	return func(ctx context.Context) error {
		frame, ok := ctx.Value(stepKey{}).(*stepFrame)
		if !ok || frame.index != index {
			return errors.New("gowuwu: next() needs the middleware context or a context derived from it")
		}
		c := frame.call
		var active *atomic.Bool
		if index < len(c.stepActive) {
			active = &c.stepActive[index]
		} else {
			active = &c.extraActive[index-len(c.stepActive)]
		}
		if !active.CompareAndSwap(false, true) {
			return errors.New("gowuwu: concurrent next() calls are not supported")
		}
		defer active.Store(false)
		frame.mu.Lock()
		defer frame.mu.Unlock()
		if frame.closed {
			return errors.New("gowuwu: next() called after middleware returned")
		}
		return c.step(ctx, index+1)
	}
}

func (c *call) step(ctx context.Context, index int) (err error) {
	c.cmdCompleted = false
	defer func() {
		if p := recover(); p != nil {
			err = panicError(p)
		}
		if err != nil {
			c.cmdCompleted = false
		}
	}()
	if index == len(c.mws) {
		err = c.execute(ctx)
		c.cmdCompleted = err == nil
		return err
	}
	frame := &stepFrame{Context: ctx, call: c, index: index}
	defer func() {
		frame.mu.Lock()
		frame.closed = true
		frame.mu.Unlock()
	}()
	return c.mws[index].run(frame, c, c.nexts[index])
}

// plan aggregates the inputs, middleware and declared errors for one view.
type plan struct {
	s        *shared
	view     View
	visiting []*resolver
	seen     map[*resolver]bool
	command  *inputPlan
	owners   map[string]*inputPlan
}

func (c *Info) plan() error {
	c.views = map[string]View{}
	var err error
	c.input, err = c.s.compileInput(c.In, true)
	c.output = readOutputType(c.Out)
	errs := []error{err, c.output.err}
	for _, ch := range append([]string{""}, channel.Names...) {
		if _, exposed := c.n.address[ch]; ch != "" && !exposed {
			continue
		}
		p := &plan{
			s: c.s, command: c.input,
			view:   View{copies: map[reflect.Type][]fieldCopy{}},
			owners: map[string]*inputPlan{},
		}
		for _, n := range c.n.above() {
			for _, m := range n.middlewares {
				if m.channel != "" && m.channel != ch {
					continue
				}
				p.view.nexts = append(p.view.nexts, nextAt(len(p.view.mws)))
				p.view.mws = append(p.view.mws, m)
				errs = append(errs, p.input(m.input), p.declare(m.errs))
			}
		}
		errs = append(errs, p.input(c.input), p.declare(c.failed))
		if ch == "http" {
			errs = append(errs, c.checkHTTP(p.view))
		}
		c.views[ch] = p.view
	}
	return errors.Join(errs...)
}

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
		t := reflect.TypeOf(e.Data)
		if p.view.errMap[t] != nil {
			continue
		}
		if i := slices.IndexFunc(p.view.Errors, func(x *Error) bool { return x.Code == e.Code }); i >= 0 {
			errs = append(errs, fmt.Errorf("%v and %v have the same code %q", reflect.TypeOf(p.view.Errors[i].Data), t, e.Code))
			continue
		}
		if p.view.errMap == nil {
			p.view.errMap = map[reflect.Type]*Error{}
		}
		p.view.errMap[t] = e
		p.view.Errors = append(p.view.Errors, e)
	}
	return errors.Join(errs...)
}

func (p *plan) resolver(r *resolver) error {
	if slices.Contains(p.visiting, r) {
		var path []string
		for _, step := range p.visiting {
			path = append(path, fmt.Sprintf("%s (%v)", step.key.ext, step.key.t))
		}
		return fmt.Errorf("resolver cycle: %s -> %s (%v)", strings.Join(path, " -> "), r.key.ext, r.key.t)
	}
	if p.seen[r] {
		return nil
	}
	p.visiting = append(p.visiting, r)
	p.view.ext = append(p.view.ext, r.key)
	err := errors.Join(p.input(r.input), p.declare(r.errs))
	p.visiting = p.visiting[:len(p.visiting)-1]
	if p.seen == nil {
		p.seen = map[*resolver]bool{}
	}
	p.seen[r] = true
	return err
}

func (p *plan) input(in *inputPlan) error {
	var errs []error
	if p.command != nil && in.typ != p.command.typ {
		if _, ok := p.view.copies[in.typ]; !ok {
			p.view.copies[in.typ] = compileCopies(in, p.command)
		}
	}
	for _, r := range in.resolvers {
		errs = append(errs, p.resolver(r.resolver))
	}
	for _, f := range in.fields {
		if f.isExt {
			continue
		}
		for _, ch := range channel.Names {
			kind, name, _ := channel.Tag(f.Tag, ch)
			if !outsideKind(kind) {
				continue
			}
			i := slices.IndexFunc(p.view.Outside, func(x Outside) bool {
				return x.Channel == ch && x.Kind == kind && strings.EqualFold(x.Name, name)
			})
			if i < 0 {
				p.view.Outside = append(p.view.Outside, Outside{ch, kind, name, f})
			} else if old := &p.view.Outside[i].Field; old.Type != f.Type {
				errs = append(errs, fmt.Errorf("%s %q has conflicting types %v and %v", kind, name, old.Type, f.Type))
			} else {
				old.Required = old.Required || f.Required
			}
		}
		if f.Name == "" {
			continue
		}
		if p.owners != nil {
			if owner := p.owners[f.Name]; owner == nil {
				p.owners[f.Name] = in
			} else if owner.typ != in.typ && (owner.hasInTransform || in.hasInTransform) {
				errs = append(errs, fmt.Errorf("%v and %v share JSON field %q with InTransform; use a resolver instead of sharing the field", owner.typ, in.typ, f.Name))
			}
		}
		i := slices.IndexFunc(p.view.Fields, func(x Field) bool { return strings.EqualFold(x.Name, f.Name) })
		if i < 0 {
			p.view.Fields = append(p.view.Fields, f)
			continue
		}
		old := &p.view.Fields[i]
		if old.Name != f.Name || old.Type != f.Type || slices.ContainsFunc(channel.Names, func(ch string) bool { return old.Tag.Get(ch) != f.Tag.Get(ch) }) {
			errs = append(errs, fmt.Errorf("%q is also in another input, with a different type, name or source", f.Name))
			continue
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

func pathParam(segment string) (string, bool) {
	if !strings.HasPrefix(segment, "{") || !strings.HasSuffix(segment, "}") {
		return "", false
	}
	name := strings.TrimSuffix(segment[1:len(segment)-1], "...")
	if name == "" {
		return "", false
	}
	for i, r := range name {
		if r != '_' && !unicode.IsLetter(r) && (i == 0 || !unicode.IsDigit(r)) {
			return "", false
		}
	}
	return name, true
}

func (c *Info) checkHTTP(v View) error {
	var errs []error
	params := map[string]bool{}
	for segment := range strings.SplitSeq(c.Address("http"), "/") {
		if !strings.ContainsAny(segment, "{}") {
			continue
		}
		name, ok := pathParam(segment)
		if !ok {
			errs = append(errs, fmt.Errorf("invalid HTTP path placeholder %q", segment))
			continue
		}
		if _, exists := params[name]; exists {
			errs = append(errs, fmt.Errorf("duplicate HTTP path placeholder %q", name))
		}
		params[name] = false
	}
	for _, f := range v.Fields {
		if !f.Normal("http") {
			continue
		}
		kind, name, _ := channel.Tag(f.Tag, "http")
		if name == "" {
			name = f.Name
		}
		bound, exists := params[name]
		switch {
		case kind == "path" || kind == "" && exists:
			switch {
			case !exists:
				errs = append(errs, fmt.Errorf("HTTP path field %q has no matching {%s}", f.Name, name))
			case bound:
				errs = append(errs, fmt.Errorf("HTTP path placeholder {%s} has more than one field", name))
			case !f.Textual():
				errs = append(errs, fmt.Errorf("HTTP path field %q must be textual", f.Name))
			default:
				params[name] = true
			}
		case kind == "query" && !f.Textual():
			errs = append(errs, fmt.Errorf("HTTP query field %q must be textual", f.Name))
		case kind == "body":
			switch method := c.Method("http"); method {
			case "GET", "DELETE", "HEAD", "OPTIONS":
				errs = append(errs, fmt.Errorf("HTTP %s cannot use a body field %q", method, f.Name))
			}
		case kind == "" && !f.Textual():
			switch method := c.Method("http"); method {
			case "GET", "DELETE", "HEAD", "OPTIONS":
				errs = append(errs, fmt.Errorf("HTTP %s query field %q must be textual", method, f.Name))
			}
		}
	}
	for name, bound := range params {
		if !bound {
			errs = append(errs, fmt.Errorf("HTTP path placeholder {%s} has no matching input field", name))
		}
	}
	for _, e := range v.Errors {
		for _, f := range e.Body() {
			switch f.Name {
			case "type", "title", "status", "code", "detail", "errors", "instance":
				errs = append(errs, fmt.Errorf("HTTP error %q uses reserved field %q", e.Code, f.Name))
			}
		}
	}
	return errors.Join(errs...)
}
