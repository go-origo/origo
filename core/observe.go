package core

import (
	"cmp"
	"context"
	"log/slog"
	"strings"

	"github.com/go-origo/origo/internal/channel"
	"github.com/go-origo/origo/internal/observe"
)

func init() {
	observe.From = func(ctx context.Context) []observe.Observer {
		v, _ := AppValue(ctx, observe.Key{})
		observers, _ := v.([]observe.Observer)
		return observers
	}
}

// Observed reports whether a module of the app has an Observe.
func (b *Built) Observed(channel.Key) bool { return b.s.observers != nil }

// observe starts the op of an invocation of c through ch. Callers check
// c.s.observers first, so an app without observers pays for that check only.
func (c *Info) observe(ctx context.Context, ch string) (context.Context, func(error, ...slog.Attr)) {
	op := observe.Op{
		Kind: observe.Command,
		Name: cmp.Or(c.Func[strings.LastIndexByte(c.Func, '/')+1:], c.String()),
	}
	if ch != "" { // empty for Call
		op.Attrs = []slog.Attr{slog.String("channel", ch)}
	}
	return observe.Start(ctx, op)
}

// endOp ends an op with the final *err. Defer it before recoverCall. The only
// panics left then, such as http.ErrAbortHandler, pass through.
func endOp(end func(error, ...slog.Attr), err *error) {
	if p := recover(); p != nil {
		perr, ok := p.(error)
		if !ok {
			perr = newPanicError(p)
		}
		end(perr)
		panic(p)
	}
	end(*err)
}
