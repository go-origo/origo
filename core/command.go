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
	info     *Info
	callFn   func(context.Context, I) (O, error)
	run      func(context.Context, source, *View) (O, error)
	callPool atomic.Pointer[sync.Pool]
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
	v, _ := c.info.viewPtr("")
	if len(v.mws) == 0 && len(v.ext) == 0 && len(v.befores) == 0 {
		return c.callDirect(ctx, in, v)
	}
	src := source{origin: c.info, isCall: true}
	if !c.info.input.onlyExt {
		src.own = reflect.ValueOf(in)
	}
	return c.run(ctx, src, v)
}

func (c *Command[I, O]) callDirect(ctx context.Context, in I, v *View) (out O, err error) {
	ctx = withRunContextNoGiven(ctx, c.info, v)
	defer recoverCall(&err)
	plan := c.info.input
	if !plan.isEmpty {
		ch := plan.channel("")
		if plan.hasInTransform || plan.hasValidate {
			in, err = prepareDirectInput(ctx, in, plan, ch, c.info)
			if err != nil {
				return out, err
			}
		} else if len(ch.validation) > 0 {
			p, slot := getInputSlot[I](&c.info.inPool)
			slot.val = in
			err = ch.validate(slot.rv, c.info)
			var zeroIn I
			slot.val = zeroIn
			p.Put(slot)
			if err != nil {
				return out, err
			}
		}
	}
	out, err = c.callFn(ctx, in)
	return out, err
}

func prepareDirectInput[I any](ctx context.Context, in I, plan *inputPlan, ch *inputChannel, origin *Info) (I, error) {
	if plan.hasInTransform {
		if err := any(&in).(inTransformer).InTransform(ctx); err != nil {
			return in, err
		}
	}
	if len(ch.validation) > 0 {
		if err := ch.validate(reflect.ValueOf(&in).Elem(), origin); err != nil {
			return in, err
		}
	}
	if plan.hasValidate {
		if err := ch.validateHook(ctx, any(&in).(inValidator), origin); err != nil {
			return in, err
		}
	}
	return in, nil
}

// View describes the inputs and errors visible to one channel.
type View struct {
	Fields         []Field
	Outside        []Outside
	Errors         []*Error
	ext            []resolverKey
	slots          map[*resolver]int
	singleResolver *resolver
	errMap         map[reflect.Type]*Error
	singleErrType  reflect.Type
	singleErr      *Error
	mws            []*middleware
	befores        [][]*middleware // Indexed by the next wrapper, or len(mws) before the command.
	nexts          []Next
	copies         map[reflect.Type][]fieldCopy
	running        Running
	directBodyOK   bool
}

// UsesExt reports whether a resolver is used by this view.
func (v View) UsesExt(name string, t reflect.Type) bool {
	return slices.Contains(v.ext, resolverKey{name, t})
}

// Info describes a registered command.
type Info struct {
	At         string
	Doc        Doc
	In, Out    reflect.Type
	viewArr    [7]*View
	extraViews map[string]*View
	n          *node
	s          *shared
	input      *inputPlan
	output     *Output
	failed     []Failure
	inPool     atomic.Pointer[sync.Pool]
	execAny    func(context.Context, source, *call) (any, error)
	execAnyPtr func(context.Context, source, *call) (any, error)
	runAny     func(*runCtx, source, *View) (any, error)
	rawHTTP    http.Handler
}

func (c *Info) viewPtr(ch string) (*View, bool) {
	if i := channelIndex(ch); i >= 0 {
		v := c.viewArr[i]
		return v, v != nil
	}
	v := c.extraViews[ch]
	return v, v != nil
}

func (c *Info) setView(ch string, v *View) {
	if i := channelIndex(ch); i >= 0 {
		c.viewArr[i] = v
		return
	}
	if c.extraViews == nil {
		c.extraViews = map[string]*View{}
	}
	c.extraViews[ch] = v
}

// For returns a copy of the view for a channel. An empty name selects Call.
func (c *Info) For(ch string) (View, bool) {
	vp, ok := c.viewPtr(ch)
	if !ok {
		return View{}, false
	}
	v := *vp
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
	v, ok := c.viewPtr(ch)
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
	for _, group := range v.befores {
		for _, hook := range group {
			check(hook.input)
		}
	}
	for _, key := range v.ext {
		check(c.s.resolvers[key].input)
	}
	check(c.input)
	return errors.Join(errs...)
}

// UsesExt reports whether the base view uses the given resolver.
func (c *Info) UsesExt(name string, t reflect.Type) bool {
	v, ok := c.viewPtr("")
	return ok && v.UsesExt(name, t)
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
		if a, ok := n.address[ch]; ok && !matchAddress(ch, a) {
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
	cmd.callFn = func(ctx context.Context, in I) (O, error) {
		// The local assignment preserves the interface identity on Go 1.27.4.
		out, failed := f(ctx, in)
		if failed != nil {
			var zero O
			return zero, failed
		}
		return out, nil
	}
	var execute func(context.Context, source, *call) (O, error)
	if reflect.TypeFor[I]() == noInputT {
		execute = func(ctx context.Context, src source, c *call) (O, error) {
			var in I
			var zero O
			if check := src.req.CheckEmpty; check != nil {
				if err := check(); err != nil {
					return zero, err
				}
			}
			if src.req.Confirm != nil {
				if err := confirm(ctx, src.req.Confirm, nil, c); err != nil {
					return zero, err
				}
			}
			if src.channel == "" && ctx.Value(givenKey{}) != nil {
				ctx = context.WithValue(ctx, givenKey{}, nil)
			}
			// The local assignment preserves the interface identity on Go 1.27.4.
			out, failed := f(ctx, in)
			return out, failed
		}
	} else {
		execute = func(ctx context.Context, src source, c *call) (O, error) {
			var in I
			var zero O
			if info.input != nil && !info.input.isEmpty {
				if info.input.poolSafe {
					p, slot := getInputSlot[I](&info.inPool)
					err := fillInputValue(ctx, src, c, slot.ptr, slot.rv, info.input)
					if err == nil {
						in = slot.val
					}
					var zeroIn I
					slot.val = zeroIn
					p.Put(slot)
					if err != nil {
						return zero, err
					}
				} else {
					var slowIn I
					if err := fillInput(ctx, src, c, &slowIn, info.input); err != nil {
						return zero, err
					}
					in = slowIn
				}
			}
			if check := src.req.CheckEmpty; check != nil && !info.input.channel(src.channel).hasNormal {
				if err := check(); err != nil {
					return zero, err
				}
			}
			if src.req.Confirm != nil {
				confirmIn := in
				if err := confirm(ctx, src.req.Confirm, &confirmIn, c); err != nil {
					return zero, err
				}
			}
			if src.channel == "" && ctx.Value(givenKey{}) != nil {
				ctx = context.WithValue(ctx, givenKey{}, nil)
			}
			// The local assignment preserves the interface identity on Go 1.27.4.
			out, failed := f(ctx, in)
			return out, failed
		}
	}
	cmd.run = func(ctx context.Context, src source, v *View) (O, error) {
		return runTyped(ctx, info, &cmd.callPool, src, v, execute)
	}
	info.execAny = func(ctx context.Context, src source, c *call) (any, error) {
		out, err := execute(ctx, src, c)
		if err != nil {
			return nil, err
		}
		return out, nil
	}
	info.execAnyPtr = func(ctx context.Context, src source, c *call) (any, error) {
		out, err := execute(ctx, src, c)
		if err != nil {
			return nil, err
		}
		return &out, nil
	}
	info.runAny = func(rc *runCtx, src source, v *View) (any, error) {
		return runAnyWith(rc, src, v, info.execAny)
	}
	n.cmds = append(n.cmds, info)
	return cmd
}

type runCtxKey struct{}

type headerState struct {
	sink      channel.ResponseHeaderSink
	headerFn  func(string, string, bool)
	capture   bool
	disabled  bool
	hideGiven bool
	mu        sync.Mutex
	closed    bool
	hdrs      []channel.ResponseHeader
}

var (
	headersDisabled        = headerState{disabled: true}
	headersDisabledNoGiven = headerState{disabled: true, hideGiven: true}
	headersClosed          = headerState{disabled: true}
)

type runCtx struct {
	context.Context
	running *Running
	hdrs    atomic.Pointer[headerState]
}

func (r *runCtx) writeHeader(name, value string, add bool) {
	st := r.hdrs.Load()
	if st != nil && st.disabled {
		return
	}
	if st == nil {
		newSt := &headerState{capture: true}
		if r.hdrs.CompareAndSwap(nil, newSt) {
			st = newSt
		} else {
			st = r.hdrs.Load()
			if st.disabled {
				return
			}
		}
	}
	if !st.capture {
		if st.sink != nil {
			st.sink.WriteResponseHeader(name, value, add)
		} else if st.headerFn != nil {
			st.headerFn(name, value, add)
		}
		return
	}
	st.mu.Lock()
	if !st.closed {
		st.hdrs = append(st.hdrs, channel.ResponseHeader{Name: name, Value: value, Add: add})
	}
	st.mu.Unlock()
}

func (r *runCtx) closeAndTakeHeaders() []channel.ResponseHeader {
	if r.hdrs.CompareAndSwap(nil, &headersClosed) {
		return nil
	}
	st := r.hdrs.Load()
	if st == nil || st.disabled || !st.capture {
		return nil
	}
	st.mu.Lock()
	st.closed = true
	out := st.hdrs
	st.hdrs = nil
	st.mu.Unlock()
	return out
}

func (r *runCtx) Value(key any) any {
	switch key.(type) {
	case runCtxKey:
		return r
	case givenKey:
		if r.running.Channel != "" {
			return nil
		}
		if st := r.hdrs.Load(); st != nil && st.hideGiven {
			return nil
		}
	case currentKey:
		return *r.running
	case responseHeaderSinkKey:
		if st := r.hdrs.Load(); st != nil && !st.disabled && st.sink != nil {
			return st.sink
		}
		return nil
	case responseHeaderKey:
		if st := r.hdrs.Load(); st != nil && !st.disabled && st.headerFn != nil {
			return st.headerFn
		}
		return nil
	}
	return r.Context.Value(key)
}

func withRunContextNoGiven(ctx context.Context, c *Info, v *View) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	var running *Running
	if v != nil {
		running = &v.running
	} else {
		running = &Running{"", c}
	}
	rc := &runCtx{
		Context: ctx,
		running: running,
	}
	rc.hdrs.Store(&headersDisabledNoGiven)
	return rc
}

//nolint:contextcheck // defensive fallback to context.Background when a caller passes nil
func withRunContextCapture(ctx context.Context, c *Info, ch string, req channel.Request, v *View, capture bool) *runCtx {
	if ctx == nil {
		ctx = context.Background()
	}
	var running *Running
	if v != nil {
		running = &v.running
	} else {
		running = &Running{ch, c}
	}
	rc := &runCtx{
		Context: ctx,
		running: running,
	}
	if !capture {
		if req.ResponseHeaderSink != nil || req.ResponseHeader != nil {
			rc.hdrs.Store(&headerState{sink: req.ResponseHeaderSink, headerFn: req.ResponseHeader})
		} else {
			rc.hdrs.Store(&headersDisabled)
		}
	}
	return rc
}

func withRunContext(ctx context.Context, c *Info, ch string, req channel.Request, v *View) context.Context {
	return withRunContextCapture(ctx, c, ch, req, v, false)
}

func runTyped[O any](ctx context.Context, c *Info, callPool *atomic.Pointer[sync.Pool], src source, v *View, execute func(context.Context, source, *call) (O, error)) (out O, err error) {
	ctx = withRunContext(ctx, c, src.channel, src.req, v)
	src.origin = c
	if len(v.mws) == 0 && len(v.ext) == 0 && len(v.befores) == 0 {
		defer recoverCall(&err)
		out, err = execute(ctx, src, nil)
		if err != nil {
			var zero O
			return zero, err
		}
		return out, nil
	}
	return runPipelineTyped(ctx, callPool, src, v, execute)
}

type callRunner interface {
	run(context.Context) error
}

type typedCall[O any] struct {
	call
	out         O
	exec        func(context.Context, source, *call) (O, error)
	inlineSlots [2]resolverSlot
}

func (tc *typedCall[O]) run(ctx context.Context) error {
	var err error
	tc.out, err = tc.exec(ctx, tc.src, &tc.call)
	return err
}

func getTypedCall[O any](ap *atomic.Pointer[sync.Pool]) (*sync.Pool, *typedCall[O]) {
	p := ap.Load()
	if p == nil {
		fresh := &sync.Pool{}
		if ap.CompareAndSwap(nil, fresh) {
			p = fresh
		} else {
			p = ap.Load()
		}
	}
	if raw := p.Get(); raw != nil {
		return p, raw.(*typedCall[O])
	}
	return p, new(typedCall[O])
}

func allocStepFrames(n int) []stepFrame {
	switch {
	case n == 0:
		return nil
	case n == 1:
		var b [1]stepFrame
		return b[:1]
	case n <= 3:
		var b [3]stepFrame
		return b[:n]
	case n <= 5:
		var b [5]stepFrame
		return b[:n]
	case n <= 8:
		var b [8]stepFrame
		return b[:n]
	default:
		return make([]stepFrame, n)
	}
}

var (
	anyCallPool atomic.Pointer[sync.Pool]
	rawCallPool atomic.Pointer[sync.Pool]
)

func runPipelineTyped[O any](ctx context.Context, callPool *atomic.Pointer[sync.Pool], src source, v *View, execute func(context.Context, source, *call) (O, error)) (out O, err error) {
	nFrames := len(v.mws)
	nSlots := len(v.ext)
	var (
		pool *sync.Pool
		tc   *typedCall[O]
	)
	if callPool != nil {
		pool, tc = getTypedCall[O](callPool)
	} else {
		tc = new(typedCall[O])
	}
	// stepFrames stays unpooled because a buggy middleware may retain next()/ctx
	// past return; call and resolverSlots are pooled safely once stepFrames close.
	if nFrames > 0 {
		tc.stepFrames = allocStepFrames(nFrames)
	}
	if nSlots > 0 {
		if nSlots <= len(tc.inlineSlots) {
			tc.slots = tc.inlineSlots[:nSlots]
		} else {
			tc.slots = make([]resolverSlot, nSlots)
		}
	}
	tc.src = src
	tc.view = v
	tc.exec = execute
	tc.runner = tc
	err = tc.step(ctx, 0, nil)
	completed := tc.cmdCompleted
	out = tc.out
	if pool != nil {
		for i := range min(nSlots, len(tc.inlineSlots)) {
			tc.inlineSlots[i].val = resolvedValue{}
			tc.inlineSlots[i].done.Store(false)
		}
		tc.src = source{}
		tc.view = nil
		tc.stepFrames = nil
		tc.slots = nil
		tc.runner = nil
		tc.exec = nil
		var zeroO O
		tc.out = zeroO
		tc.confirmErr = nil
		tc.confirmDone = false
		tc.cmdCompleted = false
		pool.Put(tc)
	}
	if err != nil {
		var zero O
		return zero, err
	}
	if !completed {
		var zero O
		return zero, errors.New("origo: middleware returned success without completing the command")
	}
	return out, nil
}

func runAnyWith(rc *runCtx, src source, v *View, execAny func(context.Context, source, *call) (any, error)) (out any, err error) {
	if len(v.mws) == 0 && len(v.ext) == 0 && len(v.befores) == 0 {
		defer recoverCall(&err)
		out, err = execAny(rc, src, nil)
		if err != nil {
			return nil, err
		}
		return out, nil
	}
	return runPipelineTyped(rc, &anyCallPool, src, v, execAny)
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
	v, ok := c.viewPtr(ch)
	if !ok || ch == "" {
		return Internal
	}
	src := source{channel: ch, req: req}
	_, err := runTyped(ctx, c, &rawCallPool, src, v, func(ctx context.Context, _ source, _ *call) (struct{}, error) {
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
	v, ok := c.viewPtr(ch)
	if !ok || ch == "" {
		return nil, Internal
	}
	rc := withRunContextCapture(ctx, c, ch, req, v, false)
	src := source{origin: c, channel: ch, req: req, directBody: v.directBodyOK}
	out, err := c.runAny(rc, src, v)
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
	v, ok := c.viewPtr(ch)
	if !ok || ch == "" {
		return nil, nil, Internal
	}
	rc := withRunContextCapture(ctx, c, ch, req, v, true)
	src := source{origin: c, channel: ch, req: req, directBody: v.directBodyOK}
	execFn := c.execAny
	if c.output != nil && c.output.canPtr && c.execAnyPtr != nil {
		execFn = c.execAnyPtr
	}
	out, err := runAnyWith(rc, src, v, execFn) //nolint:contextcheck // rc wraps caller ctx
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
		return *rc.running
	}
	if rc, ok := ctx.Value(runCtxKey{}).(*runCtx); ok && rc != nil {
		return *rc.running
	}
	c, _ := ctx.Value(currentKey{}).(Running)
	return c
}

type resolvedKind uint8

const (
	resolvedReflect resolvedKind = iota
	resolvedString
	resolvedInt
	resolvedUint
	resolvedBool
)

type resolvedValue struct {
	kind resolvedKind
	b    bool
	i64  int64
	u64  uint64
	str  string
	rv   reflect.Value
}

type resolverSlot struct {
	mu   sync.Mutex
	done atomic.Bool
	val  resolvedValue
}

type call struct {
	src          source
	view         *View
	stepFrames   []stepFrame
	slots        []resolverSlot
	runner       callRunner
	confirmErr   error
	confirmDone  bool
	cmdCompleted bool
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

func (c *call) resolve(ctx context.Context, r *resolver) (resolvedValue, error) {
	var index int
	if c.view.singleResolver == r {
		index = 0
	} else {
		index = c.view.slots[r]
	}
	slot := &c.slots[index]
	if slot.done.Load() {
		return slot.val, nil
	}
	return c.resolveSlow(ctx, r, slot)
}

func (c *call) resolveSlow(ctx context.Context, r *resolver, slot *resolverSlot) (val resolvedValue, err error) {
	slot.mu.Lock()
	if slot.done.Load() {
		val = slot.val
		slot.mu.Unlock()
		return val, nil
	}
	defer func() {
		if p := recover(); p != nil {
			slot.mu.Unlock()
			if perr, ok := p.(error); ok && errors.Is(perr, http.ErrAbortHandler) {
				panic(p)
			}
			err = panicError(p)
			return
		}
		slot.mu.Unlock()
	}()
	val, err = r.run(ctx, c)
	if err == nil {
		slot.val = val
		slot.done.Store(true)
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
	index int32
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

func waitStepFrameClosed(frame *stepFrame) {
	for frame.state.Load() != frameClosed {
		runtime.Gosched()
	}
}

func nextAt(index int) Next {
	idx := int32(index) //nolint:gosec // G115: middleware chain depth is bounded by registered middleware count
	return func(ctx context.Context) error {
		frame, ok := ctx.(*stepFrame)
		if !ok && ctx != nil {
			frame, ok = ctx.Value(stepKey{}).(*stepFrame)
		}
		if !ok || frame.index != idx {
			return errors.New("origo: next() needs the middleware context or a context derived from it")
		}
		if !frame.state.CompareAndSwap(frameOpen, frameRunning) {
			if st := frame.state.Load(); st == frameRunning || st == frameOpen {
				return errors.New("origo: concurrent next() calls are not supported")
			}
			return errors.New("origo: next() called after middleware returned")
		}
		err := frame.call.step(ctx, index+1, frame)
		releaseStepFrame(frame)
		return err
	}
}

func (c *call) stepCommand(ctx context.Context, parentFrame *stepFrame) (err error) {
	defer func() {
		if p := recover(); p != nil {
			if perr, ok := p.(error); ok && errors.Is(perr, http.ErrAbortHandler) {
				if parentFrame != nil {
					releaseStepFrame(parentFrame)
				}
				panic(p)
			}
			err = panicError(p)
		}
		if err != nil {
			c.cmdCompleted = false
		}
	}()
	err = c.runner.run(ctx)
	c.cmdCompleted = err == nil
	return err
}

func (c *call) runBefores(ctx context.Context, hooks []*middleware, parentFrame *stepFrame) (out context.Context, err error) {
	defer func() {
		if p := recover(); p != nil {
			if perr, ok := p.(error); ok && errors.Is(perr, http.ErrAbortHandler) {
				if parentFrame != nil {
					releaseStepFrame(parentFrame)
				}
				panic(p)
			}
			err = panicError(p)
		}
	}()
	for _, hook := range hooks {
		ctx, err = hook.before(ctx, c)
		if err != nil {
			return nil, err
		}
	}
	return ctx, nil
}

func (c *call) step(ctx context.Context, index int, parentFrame *stepFrame) (err error) {
	c.cmdCompleted = false
	if index < len(c.view.befores) && len(c.view.befores[index]) > 0 {
		ctx, err = c.runBefores(ctx, c.view.befores[index], parentFrame)
		if err != nil {
			return err
		}
	}
	if index == len(c.view.mws) {
		return c.stepCommand(ctx, parentFrame)
	}
	frame := &c.stepFrames[index]
	if frame.call != nil {
		// Sequential retry of a downstream step: leave the closed frame intact
		// so any lingering goroutine from the earlier attempt still sees it closed.
		frame = &stepFrame{Context: ctx, call: c, index: int32(index)} //nolint:gosec // G115: middleware chain depth is bounded by registered middleware count
	} else {
		frame.Context = ctx
		frame.call = c
		frame.index = int32(index) //nolint:gosec // G115: middleware chain depth is bounded by registered middleware count
	}
	defer func() {
		if frame.state.Swap(frameClosing) == frameRunning {
			waitStepFrameClosed(frame)
		}
		if p := recover(); p != nil {
			if perr, ok := p.(error); ok && errors.Is(perr, http.ErrAbortHandler) {
				if parentFrame != nil {
					releaseStepFrame(parentFrame)
				}
				panic(p)
			}
			err = panicError(p)
		}
		if err != nil {
			c.cmdCompleted = false
		}
	}()
	return c.view.mws[index].run(frame, c, c.view.nexts[index]) //nolint:contextcheck // frame wraps caller ctx
}

type plan struct {
	s          *shared
	view       *View
	visiting   []*resolver
	command    *inputPlan
	ownerFirst *inputPlan
	owners     map[string]*inputPlan
}

func (c *Info) plan() error {
	c.viewArr = [7]*View{}
	c.extraViews = nil
	var err error
	c.input, err = c.s.compileInput(c.In, true)
	c.output = readOutputType(c.Out)
	errs := []error{err, c.output.err}
	count := 1
	for _, ch := range channel.Names {
		if _, exposed := c.n.address[ch]; exposed {
			count++
		}
	}
	views := make([]View, count)
	viewIdx := 0
	for idx := -1; idx < len(channel.Names); idx++ {
		ch := ""
		if idx >= 0 {
			ch = channel.Names[idx]
			if _, exposed := c.n.address[ch]; !exposed {
				continue
			}
		}
		v := &views[viewIdx]
		viewIdx++
		v.running = Running{ch, c}
		p := &plan{
			s:       c.s,
			command: c.input,
			view:    v,
		}
		directBodyOK := c.input != nil && c.input.directJSON
		for _, n := range c.n.above() {
			for _, m := range n.middlewares {
				if m.channel != "" && m.channel != ch {
					continue
				}
				errs = append(errs, p.input(m.input), p.declare(m.errs))
				if directBodyOK && m.input != nil && m.input.channel(ch).hasNormal {
					directBodyOK = false
				}
				index := len(v.mws)
				if m.before != nil {
					if index >= len(v.befores) {
						v.befores = append(v.befores, make([][]*middleware, index+1-len(v.befores))...)
					}
					v.befores[index] = append(v.befores[index], m)
					continue
				}
				v.nexts = append(v.nexts, nextAt(index))
				v.mws = append(v.mws, m)
			}
		}
		errs = append(errs, p.input(c.input), p.declare(c.failed))
		if len(p.view.ext) == 1 {
			for r := range p.view.slots {
				p.view.singleResolver = r
			}
		}
		if len(p.view.errMap) == 1 {
			for t, e := range p.view.errMap {
				p.view.singleErrType = t
				p.view.singleErr = e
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
		c.setView(ch, v)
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
			if copies := compileCopies(in, p.command); len(copies) > 0 || p.view.copies != nil {
				if p.view.copies == nil {
					p.view.copies = map[reflect.Type][]fieldCopy{}
				}
				p.view.copies[in.typ] = copies
			}
		}
	}
	if p.owners == nil && (p.ownerFirst != nil || len(in.resolvers) > 0) {
		p.owners = map[string]*inputPlan{}
		if p.ownerFirst != nil {
			for _, f := range p.ownerFirst.fields {
				if !f.isExt && f.Name != "" && p.owners[f.Name] == nil {
					p.owners[f.Name] = p.ownerFirst
				}
			}
		}
	} else if p.ownerFirst == nil && p.owners == nil {
		p.ownerFirst = in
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

func (c *Info) checkHTTP(v *View) error {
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
