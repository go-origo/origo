package core

import (
	"context"
	"fmt"
	"log/slog"
	"reflect"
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

// callConfirm is Call, with a confirmation step when confirm is set.
func (c *Command[I, O]) callConfirm(ctx context.Context, in I, confirm func(string) error) (out O, err error) {
	if confirm == nil {
		// The local assignment preserves the interface identity on Go 1.27.4.
		out, err = c.Call(ctx, in)
		return out, err
	}
	if !c.info.s.done.Load() {
		return out, fmt.Errorf("origo: %s: Call needs Build first", c.info.At)
	}
	if err := c.info.s.buildErr; err != nil {
		return out, err
	}
	v, _ := c.info.viewPtr("")
	src := source{origin: c.info, isCall: true, req: channel.Request{Confirm: confirm}}
	if !c.info.input.onlyExt {
		src.own = reflect.ValueOf(in)
	}
	out, err = c.run(ctx, src, v)
	return out, err
}

func (c *Command[I, O]) callDirect(ctx context.Context, in I, v *View) (out O, err error) {
	ctx = withRunContextNoGiven(ctx, c.info, v)
	if c.info.s.observers != nil {
		var end func(error, ...slog.Attr)
		ctx, end = c.info.observe(ctx, "")
		defer endOp(end, &err)
	}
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

// Command closes the chain with a function whose input and output remain typed.
func (e *Ext[S]) Command[I, O any, L Failures](f func(context.Context, I) (O, Result[L])) *Command[I, O] {
	var l L
	n := e.open().n
	info := &Info{At: n.caller(), Doc: n.doc, Func: funcName(reflect.ValueOf(f)), In: reflect.TypeFor[I](), Out: reflect.TypeFor[O](), n: n, s: n.shared, failed: l.list()}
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
				"http":  `"POST /todos"`,
				"cli":   `"todo create"`,
				"mcp":   `"todo_create"`,
				"cron":  `"@every 1m"`,
				"ws":    `"todo.create"`,
				"grpc":  `"todo.v1.Todos/Create"`,
				"queue": `"emails.welcome"`,
			}[ch]
			n.fail("%s(%q) isn't an address such as %s", strings.ToUpper(ch), a, example)
		}
	}
	f = checkRedirect(f)
	cmd.callFn = func(ctx context.Context, in I) (O, error) {
		// The local assignment preserves the interface identity on Go 1.27.4.
		out, failed := f(ctx, in)
		if failed != nil {
			var zero O
			return zero, failed
		}
		return out, nil
	}
	execute := compileExecute(info, f)
	cmd.run = func(ctx context.Context, src source, v *View) (O, error) {
		return runTyped(ctx, info, &cmd.callPool, src, v, execute)
	}
	setAnyRunners(info, execute)
	info.callJSON = func(ctx context.Context, data []byte, item func(any) error, confirm func(string) error) (any, error) {
		var in I
		if len(data) > 0 {
			if err := channel.UnmarshalJSONStrict(data, &in); err != nil {
				return nil, ChannelError(channel.Key{}, CategoryInvalid, "invalid_input", "the input is not valid JSON for this command: "+err.Error())
			}
		}
		if item != nil {
			ctx = context.WithValue(ctx, streamSinkKey{}, item)
		}
		out, err := cmd.callConfirm(ctx, in, confirm)
		if err != nil {
			return nil, err
		}
		if item != nil {
			return nil, nil // a stream sent its items
		}
		return out, nil
	}
	n.cmds = append(n.cmds, info)
	if evs := n.allEvents(); len(evs) > 0 {
		n.listeners = append(n.listeners, &pendingListener{
			events: evs,
			direct: slices.ContainsFunc(n.above(), func(a *node) bool { return a.direct }),
			info:   info,
			bind:   func(ev EventSpec) (func(any) any, error) { return bindEventListener(cmd, ev) },
			call: func(ctx context.Context, in any) error {
				_, err := cmd.Call(ctx, in.(I))
				return err
			},
		})
	}
	return cmd
}

// compileExecute binds input and invokes f. Commands and subscriptions share it
// so input handling, CLI confirmation and error identity stay identical.
func compileExecute[I, O any, L Failures](info *Info, f func(context.Context, I) (O, Result[L])) func(context.Context, source, *call) (O, error) {
	noInput := reflect.TypeFor[I]() == noInputT
	return func(ctx context.Context, src source, c *call) (O, error) {
		var in I
		var zero O
		plan := info.input
		if !noInput {
			var err error
			if in, err = fillPooledInput[I](ctx, src, c, plan, &info.inPool); err != nil {
				return zero, err
			}
		}
		if check := src.req.CheckEmpty; check != nil && (noInput || plan == nil || !plan.channel(src.channel).hasNormal) {
			if err := check(); err != nil {
				return zero, err
			}
		}
		if src.req.Confirm != nil {
			var confirmIn any
			if !noInput {
				inCopy := in
				confirmIn = &inCopy
			}
			if err := confirm(ctx, src.req.Confirm, confirmIn, c); err != nil {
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

func setAnyRunners[O any](info *Info, execute func(context.Context, source, *call) (O, error)) {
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
}
