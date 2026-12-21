package queue

import (
	"context"
	"errors"
	"fmt"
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
	st.jobs, st.built, c.st = jobs, b, st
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
	var errs []error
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

// Serve works the queues until ctx is canceled, then lets running jobs finish.
func (c *Channel) Serve(_ channel.Key, ctx context.Context) error {
	if c.st == nil {
		return errors.New("queue: Serve before Build")
	}
	return c.st.work(ctx)
}

// Job is the typed name of a job whose command takes a T. Declare it once, next to
// the command, and bind the command to the same name with Queue.
type Job[T any] string

// Dispatch queues the job to run with in. Inside db.Transaction it joins the
// transaction. It fails, without queuing anything, when no command is bound to the
// job, when the command's input is not a T, when in breaks its validation rules or sets
// a field a job does not read, such as one a resolver fills, and inside a transaction of
// another connection than the default one, whose rollback would not drop the job: use
// db.Outside there to queue it anyway.
func (j Job[T]) Dispatch(ctx context.Context, in T, opts ...Option) error {
	st, err := module.From(ctx)
	if err != nil {
		return err
	}
	if st.jobs == nil {
		return errors.New("queue: the app has no queue channel: add queue.New() to origo.Config.Channels")
	}
	b := st.jobs[string(j)]
	if b == nil {
		return fmt.Errorf("queue: no command is bound to job %q: bind it with Queue", string(j))
	}
	if err := b.cmd.CheckInput(channel.Key{}, "queue", in); err != nil {
		return err
	}
	d := Dispatched{Job: b.name, Queue: b.queue, Input: in}
	for _, o := range opts {
		if o.apply == nil {
			return errors.New("queue: zero Option")
		}
		o.apply(ctx, &d)
	}
	if d.Within != 0 && (d.Within < time.Second || d.Within > retention) {
		return fmt.Errorf("queue: UniqueFor must be between 1s and %v", retention)
	}
	data, err := b.cmd.EncodeInput(channel.Key{}, "queue", in)
	if err != nil {
		return fmt.Errorf("queue: job %q: %w", b.name, err)
	}
	return st.insert(ctx, b, d, data)
}
