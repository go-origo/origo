package core

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"net/http"
	"reflect"
	"runtime"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/go-origo/origo/internal/channel"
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
		return out, fmt.Errorf("origo: %s: Call needs Build first", c.info.At)
	}
	if err := c.info.s.buildErr; err != nil {
		return out, err
	}
	v := c.info.views[""]
	var src source
	if !c.info.input.isEmpty || len(v.mws) != 0 || len(v.ext) != 0 {
		src.own = reflect.ValueOf(in)
	}
	return c.run(ctx, src, v)
}

// View describes the inputs and errors visible to one channel.
type View struct {
	Fields        []Field
	Outside       []Outside
	Errors        []*Error
	ext           []resolverKey
	slots         map[*resolver]int
	errMap        map[reflect.Type]*Error
	singleErrType reflect.Type
	singleErr     *Error
	mws           []*middleware
	nexts         []Next
	copies        map[reflect.Type][]fieldCopy
	running       any
	directBodyOK  bool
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
	execAny func(context.Context, source, *call) (any, error)
	runAny  func(*runCtx, source, View) (any, error)
	rawHTTP http.Handler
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

// CheckZeroInput checks builtin validation on input fields a channel leaves
// unset. It skips plans with InTransform and never invokes user callbacks.
func (c *Info) CheckZeroInput(_ channel.Key, ch string) error {
	v, ok := c.views[ch]
	if !ok {
		return nil
	}
	var errs []error
	check := func(p *inputPlan) {
		if p.hasInTransform {
			return
		}
		state := validationState{zeroInput: p}
		p.channel(ch).check(reflect.Zero(p.typ), &state)
		if len(state.bad) != 0 {
			errs = append(errs, fmt.Errorf("%v: %w", p.typ, validationErrors(c, state.bad...)))
		}
	}
	for _, mw := range v.mws {
		check(mw.input)
	}
	for _, key := range v.ext {
		check(c.s.resolvers[key].input)
	}
	check(c.input)
	return errors.Join(errs...)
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
			example := map[string]string{
				"http": `"POST /todos"`,
				"cli":  `"todo create"`,
				"mcp":  `"todo_create"`,
				"cron": `"@every 1m"`,
				"ws":   `"todo.create"`,
				"grpc": `"todo.v1.Todos/Create"`,
			}[ch]
			n.fail("%s(%q) isn't an address such as %s", strings.ToUpper(ch), a, example)
		}
	}
	execute := func(ctx context.Context, src source, c *call) (O, error) {
		var in I
		var zero O
		if info.input != nil && !info.input.isEmpty {
			if err := fillInput(ctx, src, c, &in, info.input); err != nil {
				return zero, err
			}
		}
		if check := src.req.CheckEmpty; check != nil && !info.input.channel(src.channel).hasNormal {
			if err := check(); err != nil {
				return zero, err
			}
		}
		if src.req.Confirm != nil {
			if err := confirm(ctx, src.req.Confirm, &in, c); err != nil {
				return zero, err
			}
		}
		if ctx.Value(givenKey{}) != nil {
			ctx = context.WithValue(ctx, givenKey{}, nil)
		}
		// The local assignment preserves the interface identity on Go 1.27.4.
		out, failed := f(ctx, in)
		return out, failed
	}
	cmd.run = func(ctx context.Context, src source, v View) (O, error) {
		return runTyped(ctx, info, src, v, execute)
	}
	info.run = func(ctx context.Context, src source, v View) (any, error) { return cmd.run(ctx, src, v) }
	info.execAny = func(ctx context.Context, src source, c *call) (any, error) {
		out, err := execute(ctx, src, c)
		if err != nil {
			return nil, err
		}
		return out, nil
	}
	info.runAny = func(rc *runCtx, src source, v View) (any, error) {
		return runAnyWith(rc, src, v, info.execAny)
	}
	n.cmds = append(n.cmds, info)
	return cmd
}

type runCtxKey struct{}

type runCtx struct {
	context.Context
	running        Running
	sink           channel.ResponseHeaderSink
	headerFn       func(string, string, bool)
	captureHeaders bool
	hState         atomic.Int32 // 0=open+empty, 1=active (hMu guards hdrs/hClosed), 2=closed+empty
	hMu            sync.Mutex
	hClosed        bool
	hdrs           []channel.ResponseHeader
}

func (r *runCtx) writeHeader(name, value string, add bool) {
	state := r.hState.Load()
	if state == 2 {
		return
	}
	if state == 0 && !r.hState.CompareAndSwap(0, 1) {
		if r.hState.Load() == 2 {
			return
		}
	}
	r.hMu.Lock()
	if !r.hClosed {
		r.hdrs = append(r.hdrs, channel.ResponseHeader{Name: name, Value: value, Add: add})
	}
	r.hMu.Unlock()
}

func (r *runCtx) closeAndTakeHeaders() []channel.ResponseHeader {
	if r.hState.CompareAndSwap(0, 2) {
		return nil
	}
	r.hMu.Lock()
	r.hClosed = true
	out := r.hdrs
	r.hdrs = nil
	r.hMu.Unlock()
	return out
}

func (r *runCtx) Value(key any) any {
	switch key.(type) {
	case runCtxKey:
		return r
	case currentKey:
		return r.running
	case responseHeaderSinkKey:
		if r.sink == nil {
			return nil
		}
		return r.sink
	case responseHeaderKey:
		if r.headerFn == nil {
			return nil
		}
		return r.headerFn
	}
	return r.Context.Value(key)
}

//nolint:contextcheck // defensive fallback to context.Background when a caller passes nil
func withRunContextCapture(ctx context.Context, c *Info, ch string, req channel.Request, v View, capture bool) *runCtx {
	if ctx == nil {
		ctx = context.Background()
	}
	running, ok := v.running.(Running)
	if !ok {
		running = Running{ch, c}
	}
	return &runCtx{
		Context:        ctx,
		running:        running,
		sink:           req.ResponseHeaderSink,
		headerFn:       req.ResponseHeader,
		captureHeaders: capture,
	}
}

func withRunContext(ctx context.Context, c *Info, ch string, req channel.Request, v View) context.Context {
	return withRunContextCapture(ctx, c, ch, req, v, false)
}

func runTyped[O any](ctx context.Context, c *Info, src source, v View, execute func(context.Context, source, *call) (O, error)) (out O, err error) {
	ctx = withRunContext(ctx, c, src.channel, src.req, v)
	src.origin = c
	if len(v.mws) == 0 && len(v.ext) == 0 {
		defer recoverCall(&err)
		out, err = execute(ctx, src, nil)
		if err != nil {
			var zero O
			return zero, err
		}
		return out, nil
	}
	return runPipelineTyped(ctx, src, v, execute)
}

func runPipelineTyped[O any](ctx context.Context, src source, v View, execute func(context.Context, source, *call) (O, error)) (out O, err error) {
	callState := &call{src: src, copies: v.copies, resolverSlots: v.slots, mws: v.mws, nexts: v.nexts}
	if n := len(v.ext) - len(callState.slots); n > 0 {
		callState.extraSlots = make([]resolverSlot, n)
	}
	if n := len(callState.mws) - len(callState.stepFrames); n > 0 {
		callState.extraFrames = make([]stepFrame, n)
	}
	callState.execute = func(ctx context.Context) error {
		var failed error
		out, failed = execute(ctx, callState.src, callState)
		return failed
	}
	if err = callState.step(ctx, 0); err != nil {
		var zero O
		return zero, err
	}
	if !callState.cmdCompleted {
		var zero O
		return zero, errors.New("origo: middleware returned success without completing the command")
	}
	return out, nil
}

func runAnyWith(rc *runCtx, src source, v View, execAny func(context.Context, source, *call) (any, error)) (out any, err error) {
	if len(v.mws) == 0 && len(v.ext) == 0 {
		defer recoverCall(&err)
		out, err = execAny(rc, src, nil)
		if err != nil {
			return nil, err
		}
		return out, nil
	}
	return runPipelineAny(rc, src, v, execAny)
}

func runPipelineAny(ctx context.Context, src source, v View, execAny func(context.Context, source, *call) (any, error)) (any, error) {
	callState := &call{src: src, copies: v.copies, resolverSlots: v.slots, mws: v.mws, nexts: v.nexts, execAny: execAny}
	if n := len(v.ext) - len(callState.slots); n > 0 {
		callState.extraSlots = make([]resolverSlot, n)
	}
	if n := len(callState.mws) - len(callState.stepFrames); n > 0 {
		callState.extraFrames = make([]stepFrame, n)
	}
	if err := callState.step(ctx, 0); err != nil {
		return nil, err
	}
	if !callState.cmdCompleted {
		return nil, errors.New("origo: middleware returned success without completing the command")
	}
	return callState.outAny, nil
}

func recoverCall(err *error) {
	if p := recover(); p != nil {
		if perr, ok := p.(error); ok && errors.Is(perr, http.ErrAbortHandler) {
			panic(p)
		}
		*err = panicError(p)
	}
}

func panicError(value any) error {
	return &invocationPanic{value: value, stack: string(debug.Stack())}
}

type invocationPanic struct {
	value any
	stack string
}

func (p *invocationPanic) Error() string { return fmt.Sprintf("panic: %v\n%s", p.value, p.stack) }

// RawHTTPHandler returns the raw net/http handler registered with Handler, or nil.
func (c *Info) RawHTTPHandler(_ channel.Key) http.Handler {
	if c == nil {
		return nil
	}
	return c.rawHTTP
}

// RunRaw invokes the command's middleware and resolver pipeline for ch before running fn.
func (c *Info) RunRaw(_ channel.Key, ctx context.Context, ch string, req channel.Request, fn func(context.Context)) error {
	if c == nil || !c.s.done.Load() || c.s.buildErr != nil || c.rawHTTP == nil {
		return Internal
	}
	v, ok := c.views[ch]
	if !ok || ch == "" {
		return Internal
	}
	_, err := runTyped(ctx, c, source{channel: ch, req: req}, v, func(ctx context.Context, _ source, _ *call) (struct{}, error) {
		if fn != nil {
			fn(ctx)
		}
		return struct{}{}, nil
	})
	if err != nil {
		return c.public(ctx, ch, v, err, req.OnRawError)
	}
	return nil
}

// Run invokes a command through one of its channels and translates its error.
func (c *Info) Run(_ channel.Key, ctx context.Context, ch string, req channel.Request) (any, error) {
	if c == nil || !c.s.done.Load() || c.s.buildErr != nil || c.rawHTTP != nil {
		return nil, Internal
	}
	v, ok := c.views[ch]
	if !ok || ch == "" {
		return nil, Internal
	}
	rc := withRunContextCapture(ctx, c, ch, req, v, false)
	out, err := c.runAny(rc, source{origin: c, channel: ch, req: req, directBody: v.directBodyOK}, v)
	if err != nil {
		return nil, c.public(rc, ch, v, err, req.OnRawError) //nolint:contextcheck // rc wraps caller ctx
	}
	return out, nil
}

// RunWithHeaders invokes a command through ch, capturing SetResponseHeader/AddResponseHeader
// calls inside runCtx without an extra sink allocation or fast-path mutex.
func (c *Info) RunWithHeaders(_ channel.Key, ctx context.Context, ch string, req channel.Request) (any, []channel.ResponseHeader, error) {
	if c == nil || !c.s.done.Load() || c.s.buildErr != nil || c.rawHTTP != nil {
		return nil, nil, Internal
	}
	v, ok := c.views[ch]
	if !ok || ch == "" {
		return nil, nil, Internal
	}
	rc := withRunContextCapture(ctx, c, ch, req, v, true)
	out, err := c.runAny(rc, source{origin: c, channel: ch, req: req, directBody: v.directBodyOK}, v)
	hdrs := rc.closeAndTakeHeaders()
	if err != nil {
		return nil, hdrs, c.public(rc, ch, v, err, req.OnRawError) //nolint:contextcheck // rc wraps caller ctx
	}
	return out, hdrs, nil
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
	if ctx == nil {
		return Running{}
	}
	if rc, ok := ctx.(*runCtx); ok {
		return rc.running
	}
	if rc, ok := ctx.Value(runCtxKey{}).(*runCtx); ok && rc != nil {
		return rc.running
	}
	c, _ := ctx.Value(currentKey{}).(Running)
	return c
}

type resolverSlot struct {
	mu   sync.Mutex
	done bool
	val  reflect.Value
}

type call struct {
	src           source
	copies        map[reflect.Type][]fieldCopy
	resolverSlots map[*resolver]int
	confirmDone   bool
	confirmErr    error
	slots         [2]resolverSlot
	extraSlots    []resolverSlot
	mws           []*middleware
	nexts         []Next
	stepFrames    [6]stepFrame
	extraFrames   []stepFrame
	execute       Next
	execAny       func(context.Context, source, *call) (any, error)
	outAny        any
	cmdCompleted  bool
}

func confirm(ctx context.Context, ask func(string) error, in any, c *call) error {
	if c != nil && c.confirmDone {
		return c.confirmErr
	}
	if c != nil {
		// Keep a refusal even if a middleware retries next.
		c.confirmDone = true
		c.confirmErr = Internal
	}
	var prompt string
	if confirmer, ok := in.(cliConfirmer); ok {
		prompt = confirmer.CLIConfirm(ctx)
	}
	err := ask(prompt)
	if c != nil {
		c.confirmErr = err
	}
	return err
}

func (c *call) resolve(ctx context.Context, r *resolver) (val reflect.Value, err error) {
	index := c.resolverSlots[r]
	var slot *resolverSlot
	if index < len(c.slots) {
		slot = &c.slots[index]
	} else {
		slot = &c.extraSlots[index-len(c.slots)]
	}
	slot.mu.Lock()
	defer slot.mu.Unlock()
	if slot.done {
		return slot.val, nil
	}
	defer recoverCall(&err)
	val, err = r.run(ctx, c)
	if err == nil {
		slot.val, slot.done = val, true
	}
	return val, err
}

type stepKey struct{}

const (
	frameOpen    int32 = 0
	frameRunning int32 = 1
	frameClosing int32 = 2
	frameClosed  int32 = 3
)

// stepFrame identifies the Next owner even while deeper middleware is running.
// Its atomic state machine rejects concurrent/post-return next() calls and waits
// for any in-flight next() if the owner returns early, without mutex overhead.
type stepFrame struct {
	context.Context
	call  *call
	index int
	state atomic.Int32
}

func (f *stepFrame) Value(key any) any {
	if _, ok := key.(stepKey); ok {
		return f
	}
	return f.Context.Value(key)
}

func releaseStepFrame(frame *stepFrame) {
	if !frame.state.CompareAndSwap(frameRunning, frameOpen) {
		frame.state.Store(frameClosed)
	}
}

func closeStepFrame(frame *stepFrame) {
	if frame.state.CompareAndSwap(frameOpen, frameClosed) {
		return
	}
	for {
		if frame.state.CompareAndSwap(frameOpen, frameClosed) {
			return
		}
		if frame.state.CompareAndSwap(frameRunning, frameClosing) {
			for frame.state.Load() != frameClosed {
				runtime.Gosched()
			}
			return
		}
		if frame.state.Load() == frameClosed {
			return
		}
		runtime.Gosched()
	}
}

func nextAt(index int) Next {
	return func(ctx context.Context) error {
		frame, ok := ctx.Value(stepKey{}).(*stepFrame)
		if !ok || frame.index != index {
			return errors.New("origo: next() needs the middleware context or a context derived from it")
		}
		if !frame.state.CompareAndSwap(frameOpen, frameRunning) {
			if frame.state.Load() == frameRunning {
				return errors.New("origo: concurrent next() calls are not supported")
			}
			return errors.New("origo: next() called after middleware returned")
		}
		defer releaseStepFrame(frame)
		return frame.call.step(ctx, index+1)
	}
}

func (c *call) step(ctx context.Context, index int) (err error) {
	c.cmdCompleted = false
	if index == len(c.mws) {
		defer func() {
			if p := recover(); p != nil {
				if perr, ok := p.(error); ok && errors.Is(perr, http.ErrAbortHandler) {
					panic(p)
				}
				err = panicError(p)
			}
			if err != nil {
				c.cmdCompleted = false
			}
		}()
		if c.execAny != nil {
			c.outAny, err = c.execAny(ctx, c.src, c)
		} else {
			err = c.execute(ctx)
		}
		c.cmdCompleted = err == nil
		return err
	}
	var frame *stepFrame
	if index < len(c.stepFrames) {
		frame = &c.stepFrames[index]
	} else {
		frame = &c.extraFrames[index-len(c.stepFrames)]
	}
	frame.Context = ctx
	frame.call = c
	frame.index = index
	frame.state.Store(frameOpen)
	defer func() {
		closeStepFrame(frame)
		if p := recover(); p != nil {
			if perr, ok := p.(error); ok && errors.Is(perr, http.ErrAbortHandler) {
				panic(p)
			}
			err = panicError(p)
		}
		if err != nil {
			c.cmdCompleted = false
		}
	}()
	return c.mws[index].run(frame, c, c.nexts[index]) //nolint:contextcheck // frame wraps caller ctx
}

type plan struct {
	s        *shared
	view     View
	visiting []*resolver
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
			view:   View{copies: map[reflect.Type][]fieldCopy{}, running: Running{ch, c}},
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
		if len(p.view.errMap) == 1 {
			for t, e := range p.view.errMap {
				p.view.singleErrType = t
				p.view.singleErr = e
			}
		}
		directBodyOK := c.input != nil && c.input.directJSON
		if directBodyOK {
			for _, m := range p.view.mws {
				if m.input != nil && m.input.channel(ch).hasNormal {
					directBodyOK = false
					break
				}
			}
		}
		if directBodyOK {
			for _, key := range p.view.ext {
				if r := c.s.resolvers[key]; r != nil && r.input != nil && r.input.channel(ch).hasNormal {
					directBodyOK = false
					break
				}
			}
		}
		p.view.directBodyOK = directBodyOK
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
	if _, seen := p.view.slots[r]; seen {
		return nil
	}
	p.visiting = append(p.visiting, r)
	if p.view.slots == nil {
		p.view.slots = map[*resolver]int{}
	}
	p.view.slots[r] = len(p.view.ext)
	p.view.ext = append(p.view.ext, r.key)
	err := errors.Join(p.input(r.input), p.declare(r.errs))
	p.visiting = p.visiting[:len(p.visiting)-1]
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

func (c *Info) checkHTTP(v View) error {
	var errs []error
	params := map[string]bool{}
	for segment := range strings.SplitSeq(c.Address("http"), "/") {
		if !strings.ContainsAny(segment, "{}") {
			continue
		}
		name, _, ok := channel.PathParam(segment)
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
	if c.rawHTTP == nil {
		for name, bound := range params {
			if !bound {
				errs = append(errs, fmt.Errorf("HTTP path placeholder {%s} has no matching input field", name))
			}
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
