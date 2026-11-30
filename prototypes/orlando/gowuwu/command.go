package gowuwu

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"log/slog"
	"reflect"
	"slices"
	"sync"
	"time"

	"github.com/gowuwu/gowuwu/internal/channel"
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

// wrapper runs around a command, on every channel and in every Call. next returns when the
// command is done: for a stream, after the last item was sent. Its error can also be a panic
// or a Must method below. A wrapper can read or replace c.Output.
type wrapper = func(c *Call, next Next) error
type Next = func(ctx context.Context) error

// Command is one command and everything that applies to it. Changing its fields after Build
// doesn't change how it runs.
type Command struct {
	Name, Doc string
	Fields    []Field   // of the command's input, and of its rules' inputs
	Outside   []Outside // what its rules read from each channel, outside the input
	Errors    []*Error
	In, Out   reflect.Type // In is nil without input. Out is nil without output, or a stream's item
	Output    reflect.Type // the whole output. Out is only its result
	Stream    bool
	At        string // file:line of Add

	node   *node
	wraps  []wrapper
	app    reflect.Type // the App of AppCtx[App, In], or nil
	run    func(call *Call, in any) (any, error)
	newIn  func() any
	fields []Field // the pipeline uses these three, not the public ones
	out    reflect.Type
	stream bool
	only   Channel // of an Endpoint
	nameIt func(*Command) string
	result result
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

func (c *Command) wrap(w wrapper) { c.open(); c.wraps = append(c.wraps, w) }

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
	channel Channel
	outside Channel // whose tags the rules read. After Call in a handler, the handler's
	req     channel.Request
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

// Channel is where this call came from. It is zero if it started in Go code.
func (c *Call) Channel() Channel {
	if c == nil || c.state == nil {
		return 0
	}
	return c.channel
}

// CommandName is the public name of the command that is running, such as todo.create.
func (c *Call) CommandName() string {
	if c == nil || c.state == nil {
		return ""
	}
	return c.cmd.Name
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
	_, err := c.get(c.root, inputKey{}, "input", func(c *Call) (any, error) { return nil, decode(c, c.in, c.cmd.fields, c.req.Read) })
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
)

func newCommand[A AnyApp, I, O any](n *node, fn func(*AppCtx[A, I]) (O, error)) *Command {
	c := &Command{node: n, In: reflect.TypeFor[I](), Out: reflect.TypeFor[O](), At: n.core.caller()}
	if fn == nil {
		n.fail("%s: the command is nil", c.At)
		c.Name, c.In = "nil at "+c.At, nil // no more errors about it
		return c
	}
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
		if c.result, err = resultOf(c.Out); err != nil {
			n.fail("%s: %w", c.At, err)
		}
		c.Out = c.result.typ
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

func (c *Command) resolve() {
	n := c.node
	if c.nameIt != nil && c.Name == "" {
		c.Name = c.nameIt(c)
	}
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
	for _, n := range slices.Backward(slices.Collect(n.up)) {
		for _, r := range n.rules {
			c.addRule(r)
		}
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

// Run executes the command and everything above it for a channel. Only channels can use it.
// send receives each item of a stream, or the result once every rule has finished (nil
// without a result). Errors are public *Error.
func (c *Command) Run(ctx context.Context, k channel.Key, req channel.Request, send func(out any) error) error {
	if send == nil {
		send = func(any) error { return nil }
	}
	on := Channel(k.ID())
	call := &Call{ctx: ctx, state: &state{cmd: c, channel: on, outside: on, req: req, send: send}}
	if err := c.canStart(ctx); err != nil {
		return c.public(call, err)
	}
	if !c.Exposed(on) {
		return c.public(call, fmt.Errorf("the channel %v ran a command that is not connected to it", on))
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
	if err := deliver(send, c.result.of(call.Output)); err != nil {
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
