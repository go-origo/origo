package queue

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"slices"
	"sync/atomic"
	"time"

	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/channel"
)

// Channel is the queue channel, which binds commands to jobs and works them.
type Channel struct {
	st       *state
	attached atomic.Bool
}

// New returns the queue channel, for origo.Config.Channels. The queue module
// configures it.
func New() *Channel { return &Channel{} }

// Name returns "queue".
func (*Channel) Name() string { return "queue" }

// job is a command bound to the queue channel.
type job struct {
	cmd      *core.Info
	name     string
	queue    string
	attempts int
	priority int
	timeout  time.Duration
	backoff  []time.Duration
	failure  *failureHook
	fields   *core.FieldSet
}

// Attach checks every job during Build.
func (c *Channel) Attach(k channel.Key, b *core.Built) error {
	st, err := module.From(b.AppContext(k, context.Background()))
	if err != nil {
		return err
	}
	jobs := make(map[string]*job)
	var errs []error
	for _, cmd := range b.Commands {
		view, ok := cmd.For("queue")
		if !ok {
			continue
		}
		j, err := st.compile(cmd, view)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", cmd.At, err))
			continue
		}
		jobs[j.name] = j
	}
	if err := errors.Join(errs...); err != nil {
		return err
	}
	if !c.attached.CompareAndSwap(false, true) {
		return errors.New("queue: channel already attached: call queue.New for each app")
	}
	if err := st.pickEngine(b.AppContext(k, context.Background())); err != nil {
		return err
	}
	st.jobs, st.built, c.st = jobs, b, st
	b.QueueListeners(k, func(ctx context.Context, listener *core.Info, in any) error {
		return Pending{job: listener.Address("queue"), in: in}.Dispatch(ctx)
	})
	if st.cfg.fake != nil {
		st.cfg.fake.Attempt = st.fakeAttempt
	}
	return nil
}

func (st *state) compile(cmd *core.Info, view core.View) (*job, error) {
	j := &job{
		cmd: cmd, name: cmd.Address("queue"), queue: DefaultQueue,
		attempts: st.cfg.Attempts, priority: 1, timeout: st.cfg.Timeout,
	}
	if cmd.Stream {
		return nil, errors.New("queue can't run a stream command")
	}
	if len(j.name) < 2 || len(j.name) > 128 {
		return nil, errors.New("a job name must have between 2 and 128 bytes")
	}
	if j.name[0] == '-' {
		return nil, errors.New("a job name can't start with -")
	}
	if v, ok := channel.Setting[string](cmd, onKey{}); ok {
		j.queue = v
	}
	if v, ok := channel.Setting[int](cmd, attemptsKey{}); ok {
		j.attempts = v
	}
	if v, ok := channel.Setting[int](cmd, priorityKey{}); ok {
		j.priority = v
	}
	if v, ok := channel.Setting[time.Duration](cmd, timeoutKey{}); ok {
		j.timeout = v
	}
	j.backoff, _ = channel.Setting[[]time.Duration](cmd, backoffKey{})
	j.failure, _ = channel.Setting[*failureHook](cmd, failureKey{})
	var errs []error
	if slices.Contains(cmd.Events(), Processed.Name()) {
		errs = append(errs, fmt.Errorf("job %q: a listener of queue.Processed can't be queued: each run would queue another", j.name))
	}
	if slices.ContainsFunc(j.backoff, func(d time.Duration) bool { return d < 0 }) {
		errs = append(errs, fmt.Errorf("job %q: queue.Backoff can't be negative", j.name))
	}
	if h := j.failure; h != nil && h.in != cmd.In && h.in != reflect.TypeFor[any]() {
		errs = append(errs, fmt.Errorf("job %q: queue.OnFailure takes %v, but the command's input is %v", j.name, h.in, cmd.In))
	}
	if _, ok := st.cfg.Queues[j.queue]; !ok {
		errs = append(errs, fmt.Errorf("job %q: queue %q is not in queue.Config.Queues (QUEUE_QUEUES): add it, with 0 workers if another process works it", j.name, j.queue))
	}
	if j.attempts < 1 || j.attempts > maxAttempts {
		errs = append(errs, fmt.Errorf("job %q: queue.Attempts must be between 1 and %d", j.name, maxAttempts))
	}
	if j.priority < 1 || j.priority > 4 {
		errs = append(errs, fmt.Errorf("job %q: queue.Priority must be between 1 and 4", j.name))
	}
	if j.timeout <= 0 && j.timeout != NoTimeout {
		errs = append(errs, fmt.Errorf("job %q: queue.Timeout must be positive, or queue.NoTimeout", j.name))
	}
	if cmd.ReadsJSON(uniqueField) {
		errs = append(errs, fmt.Errorf("job %q: the input field %q is reserved by queue.UniqueBy: rename it", j.name, uniqueField))
	}
	var fields []core.Field
	for _, f := range view.Fields {
		if !f.Normal("queue") {
			continue
		}
		fields = append(fields, f)
		if f.Required && !cmd.ReadsJSON(f.Name) {
			errs = append(errs, fmt.Errorf("job %q: a middleware, Before or resolver requires %q, which the command's input does not have, so Dispatch can't give it: add it to the input", j.name, f.Name))
		}
	}
	j.fields = core.NewFieldSet(fields)
	return j, errors.Join(errs...)
}

// Serve works the queues until ctx is canceled, then lets running jobs finish. With
// QUEUE_DRIVER=sync or discard there are none, and it only waits.
func (c *Channel) Serve(_ channel.Key, ctx context.Context) error {
	if c.st == nil {
		return errors.New("queue: Serve before Build")
	}
	if _, ok := c.st.engine.(*inline); ok {
		if c.st.auto && len(c.st.kinds()) > 0 {
			slog.WarnContext(ctx, "queue: no database is configured, so each job runs inside its Dispatch, once: set DATABASE_URL, or QUEUE_DRIVER=sync to keep it so")
		}
		<-ctx.Done()
		return nil
	}
	return c.st.engine.work(ctx, workOptions{})
}
