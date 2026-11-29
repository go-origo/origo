package gowuwu

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"log/slog"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
)

// Nothing is never created.
type Nothing struct{}

// NoInput is the input of a command that needs nothing: give nil to Call.
type NoInput = *Nothing

// NoOutput is the output of a command that returns nothing: return nil, err.
type NoOutput = *Nothing

// Stream is the output of a command that sends many values.
type Stream[T any] = iter.Seq2[T, error]

// ---- what extension authors write -----------------------------------------

// Wrapper runs around a command, on every channel and in every Call. next returns when the
// command is done: for a stream, after the last item was sent. Its error can also be a panic
// or a Must method below. A wrapper can read or replace c.Output.
type Wrapper = func(c *Call, next Next) error
type Next = func(ctx context.Context) error

// Command is one command and everything that applies to it. Changing its fields after Build
// doesn't change how it runs.
type Command struct {
	Name, Doc string
	Fields    []Field
	Errors    []*Error
	In, Out   reflect.Type // In is nil without input. Out is nil without output, or a stream's item
	Output    reflect.Type // the whole output. Out is only its body
	Stream    bool
	At        string // file:line of Add

	node   *node
	wraps  []Wrapper
	app    reflect.Type // the App of AppCtx[App, In], or nil
	fn     funcPtr      // how Call recognises it. nil for an endpoint
	method bool         // fn is a method value that captured only a pointer
	run    func(call *Call, in any) (any, error)
	newIn  func() any
	fields []Field // the pipeline uses these three, not the public ones
	out    reflect.Type
	stream bool
	bare   bool // made by Test
	on     map[string]string
	only   string
	body   body
}

func (c *Command) String() string { return c.At + ": " + c.Name }

// Find returns the nearest setting of type T. All returns every one, outermost first.
func (c *Command) Find[T any]() (T, bool) { return find[T](c.node) }
func (c *Command) All[T any]() []T        { return all[T](c.node) }

func (c *Command) open() {
	if c.node.core.state.Load() > building {
		panic("gowuwu: " + c.Name + ": every command is final now, so it can't change: use Each")
	}
}

// Wrap adds code around this command. Later wrappers are closer to the command.
func (c *Command) Wrap(w Wrapper) { c.open(); c.wraps = append(c.wraps, w) }

// Expose says where a channel offers this command. Run refuses every other channel, and two
// commands can't share an address.
func (c *Command) Expose(channel, address string) {
	c.open()
	if channel == "" { // it would look like a call from Go
		c.node.fail("%v: Expose needs the name of the channel", c)
	}
	if old, ok := c.on[channel]; ok {
		c.node.fail("%v: %s is connected to both %q and %q: keep one", c, channel, old, address)
	}
	c.on[channel] = address
}

// Exposed returns the address given to Expose.
func (c *Command) Exposed(channel string) (address string, ok bool) {
	address, ok = c.on[channel]
	return address, ok && (c.only == "" || c.only == channel)
}

// ---- the context ----------------------------------------------------------

// Call is one execution of a command. Its context never changes: next(ctx) makes a new Call
// that shares the same state. The context of the command itself ends when it returns.
type Call struct {
	ctx context.Context
	*state
	try       *try   // only in the command itself, not in Wraps and values
	computing *entry // the value whose function has this Call
	endpoint  bool   // this Call is the context of an Endpoint's own code
}

// try is one run of the command itself. A Wrap can start more than one.
type try struct {
	outer   context.Context // the one that cancel doesn't end
	cancel  context.CancelCauseFunc
	stopped mark
}

type state struct {
	cmd     *Command
	req     Request
	in      any
	root    *store
	mu      sync.Mutex
	send    func(any) error
	looping bool // the body of the caller's loop over a stream is running
	stopped mark // for stops that don't belong to a try or a value

	Output any // the result, after next. Streams don't have one
}

func (c *Call) context() context.Context {
	if c == nil || c.ctx == nil {
		return context.Background()
	}
	return c.ctx
}
func (c *Call) Deadline() (time.Time, bool) { return c.context().Deadline() }
func (c *Call) Done() <-chan struct{}       { return c.context().Done() }
func (c *Call) Err() error                  { return c.context().Err() }
func (c *Call) Value(key any) any {
	if key == (callKey{}) {
		return c
	}
	return c.context().Value(key)
}

// Channel is where this call came from, such as "http" or "cli". It is empty if it started
// in Go code.
func (c *Call) Channel() string {
	if c == nil || c.state == nil {
		return ""
	}
	return c.req.Channel
}

// Meta reads what a channel received with the input, such as an HTTP header or --meta on
// the CLI. In a call from Go it is empty, except in a handler, which shares its own. Use
// Value.With to give something else.
func (c *Call) Meta(key string) string {
	if c == nil || c.state == nil || c.req.Meta == nil {
		return ""
	}
	return c.req.Meta(key)
}

// SetMeta adds something to the reply, such as an HTTP header. Channels may ignore it.
func (c *Call) SetMeta(key, value string) {
	if c != nil && c.state != nil && c.req.SetMeta != nil {
		c.req.SetMeta(key, value)
	}
}

// Find is Command.Find for the command that is running.
func (c *Call) Find[T any]() (v T, ok bool) {
	if c == nil || c.state == nil {
		return
	}
	return c.cmd.Find[T]()
}

// Input returns a pointer to the validated input. It is read once, when first needed.
func (c *Call) Input() (any, error) {
	if c == nil || c.state == nil {
		return nil, errNoCall
	}
	if c.cmd.bare {
		return c.in, nil
	}
	_, err := c.get(c.root, inputKey{}, "input", func(c *Call) (any, error) { return nil, c.cmd.decode(c) })
	if err != nil {
		return nil, err
	}
	return c.in, nil
}

// AppCtx is what a command receives. Ext has the methods of every extension in App. An app
// names it once:
//
//	type Ctx[In any] = gowuwu.AppCtx[App, In]
type AppCtx[App AnyApp, In any] struct {
	*call
	In  In
	ext App
}

type call = Call

// Ctx is for commands that don't use Ext.
type Ctx[In any] = AppCtx[NoApp, In]

// Ext has what the extensions in App add to commands, such as c.Ext().User(). It returns a
// copy, and Go doesn't allow pointer methods on it. So chain methods don't compile here.
func (c *AppCtx[App, In]) Ext() App { return c.ext }

// ---- building -------------------------------------------------------------

var (
	nothingT = reflect.TypeFor[*Nothing]()
	noAppT   = reflect.TypeFor[NoApp]()
	errorT   = reflect.TypeFor[error]()

	// Only F, T.M-fm and (*T).M-fm are names the user wrote. A closure can be called wrap.func1,
	// but also wrap.1 after inlining, so it is safer to list what is accepted.
	named = regexp.MustCompile(`^[\pL_][\pL\pN_]*(\[\.\.\.\])?$|^(\(\*)?[\pL_][\pL\pN_]*(\[\.\.\.\])?\)?\.[\pL_][\pL\pN_]*-fm$`)
)

func newCommand[A AnyApp, I, O any](n *node, fn func(*AppCtx[A, I]) (O, error)) *Command {
	c := &Command{node: n, In: reflect.TypeFor[I](), Out: reflect.TypeFor[O](), At: n.core.caller()}
	if fn == nil {
		n.fail("%s: the command is nil", c.At)
		c.Name, c.In = "nil at "+c.At, nil // no more errors about it
		return c
	}
	c.fn = pointerTo(fn)
	c.method = layoutKnown && isPointerMethod(c.fn)
	c.Name = nameOf(funcName(c.fn))
	if t := reflect.TypeFor[A](); t != noAppT {
		c.app = t
	}
	if c.In == nothingT {
		c.In = nil
	}
	if c.Out.Kind() == reflect.Func {
		if !c.Out.CanSeq2() || c.Out.In(0).In(1) != errorT {
			n.fail("%s: %v is not a supported output: use gowuwu.Stream[T]", c.At, c.Out)
			return c
		}
		c.Stream, c.Out = true, c.Out.In(0).In(0)
	} else if c.Out == nothingT {
		c.Out = nil
	}
	if c.Out != nil && (c.Out.Kind() == reflect.Interface || c.Out.Kind() == reflect.Chan) {
		n.fail("%s: %v is not a supported output: its JSON schema is unknown, so use a concrete type", c.At, c.Out)
	}
	c.out, c.stream = c.Out, c.Stream
	if c.Output = c.Out; c.Out != nil && !c.Stream {
		var err error
		if c.body, err = bodyPlan(c.Out); err != nil {
			n.fail("%s: %w", c.At, err)
		}
		c.Out = c.body.typ
	}
	c.newIn = func() any { return new(I) }
	c.run = func(call *Call, in any) (any, error) {
		x := &AppCtx[A, I]{call: call, In: *in.(*I)} // a new one each time, so a Wrap can retry
		if c.app != nil {
			bindExt(reflect.ValueOf(&x.ext).Elem(), call)
		}
		return fn(x)
	}
	return c
}

func nameOf(full string) string {
	s := full[strings.LastIndexByte(full, '/')+1:]
	_, s, _ = strings.Cut(s, ".")
	if !named.MatchString(s) || strings.HasPrefix(full, "reflect.") {
		return ""
	}
	parts := strings.Split(strings.NewReplacer("(*", "", ")", "", "[...]", "", "-fm", "").Replace(s), ".")
	for i := range parts {
		parts[i] = camel(parts[i])
	}
	return strings.Join(parts, ".")
}

func (c *Command) resolve() {
	n := c.node
	c.on = map[string]string{}
	if c.app != nil {
		for f := range c.app.Fields() {
			if hasValues(f.Type) && !n.core.installed[mixinName(f.Type)] {
				n.fail("%v uses %v, which has %s, but this app doesn't: add it to this app's type", c, c.app, shortName(f.Type))
			}
		}
	}
	if c.In != nil {
		var err error
		if c.fields, err = fieldsOf(c.In); err != nil {
			n.fail("%v: %w", c, err)
		}
		c.Fields = slices.Clone(c.fields)
	}
}

// extend runs the Each hooks, outermost first.
func (c *Command) extend() {
	for _, n := range slices.Backward(slices.Collect(c.node.up)) {
		for _, f := range n.each {
			if err := f(c); err != nil {
				c.node.fail("%v: %w", c, err)
			}
		}
	}
}

// ---- running --------------------------------------------------------------

// Request is what a channel gives to a command.
type Request struct {
	Channel string // the name given to Expose
	Meta    func(key string) string
	SetMeta func(key, value string)
	Read    func(f Field) (v Raw, ok bool, err error) // ok is false when the caller didn't send it
	Prepare func(in any) error                        // after Read and before InTransform: for the channel's own input method
	Confirm func() error                              // after validation, right before the command
	Details func(out any) error                       // the whole output. Without it, a channel gets only the body
}

// Run executes the command and everything above it for a channel. send receives each item of
// a stream, or the output once every wrapper has finished (nil without output). Errors are
// public *Error.
func (c *Command) Run(ctx context.Context, req Request, send func(out any) error) error {
	call := &Call{ctx: ctx, state: &state{cmd: c, req: req, send: send}}
	if err := c.canStart(ctx); err != nil {
		return c.public(call, err)
	}
	if _, ok := c.Exposed(req.Channel); !ok {
		return c.public(call, fmt.Errorf("the channel %q ran a command that is not connected to it", req.Channel))
	}
	call.in = c.newIn()
	if err := c.start(call); err != nil {
		return c.public(call, err)
	}
	if c.stream {
		return nil
	}
	if req.Details != nil && call.Output != nil {
		if err := req.Details(call.Output); err != nil {
			return c.public(call, err)
		}
	}
	if err := deliver(send, c.body.of(call.Output)); err != nil {
		return c.public(call, err)
	}
	return nil
}

//go:noinline
func deliver(send func(any) error, out any) (err error) {
	defer func() {
		if e := failure(recover(), nil, nil, ""); e != nil {
			err = e
		}
	}()
	return send(out)
}

// caught turns a panic or a Stop into an error at each step, so every wrapper sees it. The
// body of the caller's loop over a stream isn't part of the command, so it doesn't count.
func (c *Call) caught(err *error) {
	var lost *stop
	if c.try != nil {
		lost = c.try.stopped.Swap(ended)
	}
	if c.looping {
		return
	}
	r := recover()
	if s := c.stopped.take(); lost == nil {
		lost = s
	}
	if e := failure(r, lost, c.state, ""); e != nil {
		*err = e
	}
}

//go:noinline
func (c *Command) invoke(call *Call, i int) (err error) {
	if i == len(c.wraps) {
		t := &try{outer: call.context()}
		call = &Call{state: call.state, try: t}
		call.ctx, t.cancel = context.WithCancelCause(t.outer)
		defer t.cancel(nil)
	}
	defer call.caught(&err)
	if i < len(c.wraps) {
		return c.wraps[i](call, func(ctx context.Context) error {
			if ctx == call {
				return c.invoke(call, i+1)
			}
			return c.invoke(&Call{ctx: ctx, state: call.state}, i+1)
		})
	}
	in, err := call.Input()
	if err != nil {
		return err
	}
	if call.req.Confirm != nil {
		if err := call.req.Confirm(); err != nil {
			return &readError{err}
		}
	}
	out, err := c.run(call, in)
	if err != nil {
		return err
	}
	if !c.stream {
		call.Output = out
		return nil
	}
	items := reflect.ValueOf(out)
	if items.IsNil() {
		return errors.New("the command returned a nil stream and a nil error")
	}
	for v, e := range items.Seq2() {
		if err, _ := e.Interface().(error); err != nil {
			return err
		}
		if err := call.Err(); err != nil {
			return err
		}
		if err := call.send(v.Interface()); err != nil {
			return err
		}
	}
	return call.Err()
}

func (c *Command) public(call *Call, err error) error {
	if f, ok := errors.AsType[Failure](err); ok {
		e := publicOf(f)
		_, fromChannel := errors.AsType[*readError](err)
		if fromChannel || e.builtin || slices.ContainsFunc(c.Errors, func(d *Error) bool { return d.Code == e.Code }) {
			return e
		}
		err = fmt.Errorf("the error %q isn't declared by this command or by a rule above it: %w", e.Code, err)
	}
	slog.Error("command failed", "command", c.Name, "channel", call.Channel(), "error", err)
	return errInternal
}
