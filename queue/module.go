package queue

import (
	"cmp"
	"context"
	"maps"
	"slices"
	"time"

	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/channel"
	modulejob "github.com/go-origo/origo/internal/job"
)

func init() {
	modulejob.Bind, modulejob.Dispatch, modulejob.DispatchMany = bindModule, dispatchModule, dispatchManyModule
}

// bindModule starts the job of a module of this repository. Modules are set up once all
// of them have started, so Queues is final.
func bindModule(app *core.App, name string, o modulejob.Options) (*core.App, error) {
	if !app.HasChannel(channel.Key{}, "queue") {
		return nil, nil
	}
	st, err := module.Of(app)
	if err != nil {
		return nil, err
	}
	if _, ok := st.cfg.Queues[DefaultQueue]; o.Queue == "" && !ok {
		o.Queue = slices.Min(slices.Collect(maps.Keys(st.cfg.Queues)))
	}
	return app.Connect(channel.Key{}, "queue", name, channelOptions(On(cmp.Or(o.Queue, DefaultQueue)), Attempts(o.Attempts), Backoff(o.Backoff...))...), nil
}

func dispatchModule(ctx context.Context, name string, in any, delay time.Duration) error {
	p := Pending{job: name, in: in}
	if delay > 0 {
		p.opts = []Option{Delay(delay)}
	}
	return p.Dispatch(ctx)
}

func dispatchManyModule(ctx context.Context, name string, ins []any) error {
	ps := make([]Pending, len(ins))
	for i, in := range ins {
		ps[i] = Pending{job: name, in: in}
	}
	return dispatch(ctx, ps, "")
}
