package queue

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"

	"github.com/go-origo/origo/core"
	db "github.com/go-origo/origo/database"
	"github.com/go-origo/origo/internal/channel"
	"github.com/go-origo/origo/internal/commit"
)

// Dispatched describes a dispatched job.
type Dispatched struct {
	// Job is its name and Queue the queue it waits in.
	Job, Queue string
	// Input is the value given to Dispatch.
	Input any
	// At is when it may run at the earliest; zero is now.
	At time.Time
	// Unique is set by Unique, UniqueBy and UniqueFor, Key by UniqueBy and Within by
	// UniqueFor.
	Unique bool
	Key    string
	Within time.Duration
	// Debounce is the key of Debounce.
	Debounce string
	// Chain holds the jobs that follow it, and Batch is the ID of its batch.
	Chain []Dispatched
	Batch string

	delay, maxWait time.Duration
	debounced      bool
	timed, keyed   bool // by Delay or At, and by UniqueBy
}

// Option changes one Dispatch.
type Option struct{ apply func(*Dispatched) }

// Delay runs the job after d at the earliest, counted from core.Now, and in a chain
// from the end of the previous job. Workers compare with the real time, so under a
// frozen clock check the time in queuetest instead.
func Delay(d time.Duration) Option {
	return Option{func(x *Dispatched) { x.At, x.delay, x.timed = time.Time{}, d, true }}
}

// At runs the job at t at the earliest.
func At(t time.Time) Option {
	return Option{func(x *Dispatched) { x.At, x.delay, x.timed = t, 0, true }}
}

// Unique drops the job when one with the same name and input is still waiting,
// running or to be retried.
func Unique() Option { return Option{func(x *Dispatched) { x.Unique = true }} }

// UniqueBy is Unique for jobs with the same name and key, whatever their inputs. With
// UniqueFor it sets what that one compares. An empty key fails the dispatch.
func UniqueBy(key string) Option {
	return Option{func(x *Dispatched) { x.Unique, x.Key, x.keyed = true, key, true }}
}

// UniqueFor drops the job when one with the same name and input, completed ones included
// but not those given up, is to run in the same period: time is split in periods of d,
// from 1 second to 24 hours, so two dispatches around a boundary both run.
func UniqueFor(d time.Duration) Option {
	if d == 0 {
		d = -1 // refused, not Unique
	}
	return Option{func(x *Dispatched) { x.Unique, x.Within = true, d }}
}

// Debounce runs only the last of the jobs with the same name and key dispatched less
// than wait apart, wait after it: each one replaces the one still waiting. A positive
// limit is the longest the first of them can be put off, so that a steady stream still
// runs. It does not combine with Delay or At.
func Debounce(key string, wait, limit time.Duration) Option {
	return Option{func(x *Dispatched) {
		x.At, x.delay, x.maxWait, x.Debounce, x.debounced = time.Time{}, wait, limit, key, true
	}}
}

// Job is the typed name of a job whose command takes a T. Declare it once, next to
// the command, and bind the command to the same name with Queue.
type Job[T any] string

// Name returns the name of the job.
func (j Job[T]) Name() string { return string(j) }

// Dispatch queues the job to run with in. Inside db.Transaction it joins the
// transaction. It fails, without queuing anything, when no command is bound to the
// job, when the command's input is not a T, when in breaks its validation rules or sets
// a field a job does not read, such as one a resolver fills, and inside a transaction of
// another connection than the default one, whose rollback would not drop the job: use
// db.Outside there to queue it anyway.
func (j Job[T]) Dispatch(ctx context.Context, in T, opts ...Option) error {
	return j.With(in, opts...).Dispatch(ctx)
}

// DispatchMany queues the job once for each of ins, all of them or, on an error, none.
// With QUEUE_DRIVER=sync they all run, and it returns the errors of those that failed.
func (j Job[T]) DispatchMany(ctx context.Context, ins []T, opts ...Option) error {
	ps := make([]Pending, len(ins))
	for i, in := range ins {
		ps[i] = j.With(in, opts...)
	}
	return dispatch(ctx, ps, "")
}

// With returns the job with its input, for Chain and Batch.
func (j Job[T]) With(in T, opts ...Option) Pending {
	return Pending{job: string(j), in: in, opts: opts}
}

// Pending is a job, or a chain of them, to dispatch.
type Pending struct {
	job  string
	in   any
	opts []Option
	next []Pending
}

// Chain returns jobs that run one after another: each is queued in the transaction that
// completes the previous one, so none is lost or doubled. When one is given up the
// others don't run, unless queue:retry makes it succeed. Every input is checked at the
// dispatch. A chain can be a job of a Batch, but not of another chain, and only its
// first job can be unique or debounced.
func Chain(first Pending, next ...Pending) Pending {
	first.next = append(slices.Clone(first.next), next...)
	return first
}

// Dispatch queues p, as Job.Dispatch does.
func (p Pending) Dispatch(ctx context.Context) error { return dispatch(ctx, []Pending{p}, "") }

// link is a job stored to be queued later.
type link struct {
	Job   string         `json:"job"`
	Queue string         `json:"queue"`
	Input jsontext.Value `json:"input"`
	At    time.Time      `json:"at,omitzero"`
	Delay time.Duration  `json:"delay,omitzero"`
}

// meta is what River stores of a job for this package.
type meta struct {
	Chain    []link    `json:"chain,omitzero"`
	Batch    string    `json:"batch,omitzero"`
	Debounce *string   `json:"debounce,omitzero"`
	Since    time.Time `json:"since,omitzero"` // the first dispatch of a debounced job
}

type metadata struct {
	Origo meta `json:"origo,omitzero"`
}

// ready is a checked and encoded job.
type ready struct {
	job  *job
	d    Dispatched
	data []byte
	meta meta
}

func dispatch(ctx context.Context, ps []Pending, batch string) error {
	st, err := attached(ctx)
	if err != nil {
		return err
	}
	rs, err := st.prepareAll(ps, false)
	if err != nil || len(rs) == 0 {
		return err
	}
	for i := range rs {
		rs[i].meta.Batch, rs[i].d.Batch = batch, batch
	}
	return st.insert(ctx, rs)
}

func (st *state) prepareAll(ps []Pending, later bool) ([]ready, error) {
	rs := make([]ready, len(ps))
	for i, p := range ps {
		var err error
		if rs[i], err = st.prepare(p, later); err != nil {
			return nil, err
		}
	}
	return rs, nil
}

// prepare checks p; later is for a job queued once others ran.
func (st *state) prepare(p Pending, later bool) (ready, error) {
	b := st.jobs[p.job]
	if b == nil {
		return ready{}, fmt.Errorf("queue: no command is bound to job %q: bind it with Queue", p.job)
	}
	if err := b.cmd.CheckInput(channel.Key{}, "queue", p.in); err != nil {
		return ready{}, err
	}
	d := Dispatched{Job: b.name, Queue: b.queue, Input: p.in}
	for _, o := range p.opts {
		if o.apply == nil {
			return ready{}, errors.New("queue: zero Option")
		}
		o.apply(&d)
	}
	switch {
	case d.Within != 0 && (d.Within < time.Second || d.Within > retention):
		return ready{}, fmt.Errorf("queue: UniqueFor must be between 1s and %v", retention)
	case d.keyed && d.Key == "":
		return ready{}, errors.New("queue: UniqueBy needs a key")
	case d.debounced && (d.timed || d.delay <= 0 || d.maxWait < 0):
		return ready{}, errors.New("queue: Debounce needs a positive wait, without another Delay or At")
	case d.debounced && d.Unique:
		return ready{}, errors.New("queue: a job can't be both unique and debounced")
	case later && (d.debounced || d.Unique):
		return ready{}, fmt.Errorf("queue: job %q: only the first job of a chain, outside a batch, can be unique or debounced", b.name)
	case later && len(p.next) > 0:
		return ready{}, errors.New("queue: a chain can't be inside another chain or a batch callback")
	}
	data, err := b.cmd.EncodeInput(channel.Key{}, "queue", p.in)
	if err != nil {
		return ready{}, fmt.Errorf("queue: job %q: %w", b.name, err)
	}
	r := ready{job: b, d: d, data: data}
	next, err := st.prepareAll(p.next, true)
	if err != nil {
		return ready{}, err
	}
	r.meta.Chain = links(next)
	for _, n := range next {
		r.d.Chain = append(r.d.Chain, n.d)
	}
	return r, nil
}

func links(rs []ready) []link {
	var out []link
	for _, r := range rs {
		out = append(out, link{Job: r.job.name, Queue: r.d.Queue, Input: r.data, At: r.d.At, Delay: r.d.delay})
	}
	return out
}

// follow returns the jobs of stored links, the first of which carries the others.
func (st *state) follow(chain []link, batch string) (ready, error) {
	first := chain[0]
	b := st.jobs[first.Job]
	if b == nil {
		return ready{}, fmt.Errorf("queue: no command is bound to job %q, which comes next", first.Job)
	}
	return ready{
		job: b, data: first.Input, meta: meta{Chain: chain[1:], Batch: batch},
		d: Dispatched{Job: first.Job, Queue: first.Queue, At: first.At, delay: first.Delay},
	}, nil
}

// retention is how long completed jobs are kept, River's default.
const retention = 24 * time.Hour

var errForeign = errors.New("queue: Dispatch inside a transaction of another connection: jobs live in the default one, so a rollback would not drop the job; use db.Outside(ctx) to queue it anyway")

// checkForeign fails inside a transaction of another connection than the default one.
// Without a database there is none to check.
func checkForeign(ctx context.Context) error {
	c, err := commit.AcquireSQL(db.Connection(ctx, ""))
	if err != nil {
		return nil //nolint:nilerr // see above
	}
	c.Release()
	if c.Foreign {
		return errForeign
	}
	return nil
}

// faked reports whether tests record the job instead of storing it.
func (st *state) faked(name string) bool { return st.cfg.fake != nil && st.cfg.fake.Fakes(name) }

// timed sets when the jobs with a delay run, and returns rs.
func timed(ctx context.Context, rs []ready) []ready {
	for i := range rs {
		if d := &rs[i].d; d.delay != 0 {
			wait := d.delay
			if d.debounced && d.maxWait > 0 {
				wait = min(wait, d.maxWait)
			}
			d.At = core.Now(ctx).Add(wait)
		}
	}
	return rs
}

// insert gives rs to the engine, or to the fake of a test.
func (st *state) insert(ctx context.Context, rs []ready) error {
	var stored, faked []ready
	for _, r := range timed(ctx, rs) {
		if st.faked(r.job.name) {
			faked = append(faked, r)
		} else {
			stored = append(stored, r)
		}
	}
	if len(faked) > 0 {
		if err := st.insertFake(ctx, faked); err != nil {
			return err
		}
	}
	if len(stored) == 0 {
		return nil
	}
	return st.engine.insert(ctx, stored)
}

func (st *state) insertFake(ctx context.Context, rs []ready) error {
	if err := checkForeign(ctx); err != nil {
		return err
	}
	return db.AfterCommit(ctx, func(ctx context.Context) error {
		for _, r := range rs {
			if err := st.cfg.fake.Insert(ctx, r.d); err != nil {
				return err
			}
		}
		return nil
	})
}

func (e *stored) insert(ctx context.Context, rs []ready) error {
	c, err := database(ctx)
	if err != nil {
		return err
	}
	c.Release() // store takes it again: a transaction has one user at a time
	if c.Foreign {
		return errForeign
	}
	oneByOne := slices.ContainsFunc(rs, func(r ready) bool { return r.d.debounced || r.d.Unique && len(rs) > 1 })
	if oneByOne && c.Tx == nil {
		return db.Transaction(db.Connection(ctx, ""), func(ctx context.Context) error { return e.store(ctx, rs) })
	}
	return e.store(ctx, rs)
}

// store writes rs through River. Unique or debounced jobs need the transaction of ctx
// unless there is only a unique one: River can't store two that are the same at once.
func (e *stored) store(ctx context.Context, rs []ready) error {
	c, err := database(ctx)
	if err != nil {
		return err
	}
	defer c.Release()
	client, err := e.river(c)
	if err != nil {
		return err
	}
	var many []river.InsertManyParams
	flush := func() error {
		if len(many) == 0 {
			return nil
		}
		var err error
		if c.Tx != nil {
			_, err = client.InsertManyTx(ctx, c.Tx, many)
		} else {
			_, err = client.InsertMany(ctx, many)
		}
		many = nil
		if err != nil {
			return fail(ctx, c, err)
		}
		return nil
	}
	for _, r := range rs {
		if r.d.debounced {
			if err := debounce(ctx, c, &r); err != nil {
				return fail(ctx, c, err)
			}
		}
		params, err := r.params()
		if err != nil {
			return err
		}
		many = append(many, params)
		if r.d.Unique || r.d.debounced {
			if err := flush(); err != nil {
				return err
			}
		}
	}
	return flush()
}

var takeDebounced = query{
	postgres: "DELETE FROM river_job WHERE kind = $1 AND state IN ('available', 'scheduled') AND metadata @> jsonb_build_object('origo', jsonb_build_object('debounce', $2::text)) RETURNING metadata",
	sqlite:   "DELETE FROM river_job WHERE kind = $1 AND state IN ('available', 'scheduled') AND metadata->'origo'->>'debounce' = $2 RETURNING json(metadata)",
}

// debounce deletes the job that r replaces, and keeps r within the limit of the first.
func debounce(ctx context.Context, c commit.SQL, r *ready) error {
	r.meta.Debounce, r.meta.Since = &r.d.Debounce, core.Now(ctx)
	if c.Postgres { // on SQLite the transaction is the only writer
		if _, err := c.Tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock(hashtextextended($1, 0))", "origo/queue:"+r.job.name+":"+r.d.Debounce); err != nil {
			return err
		}
	}
	var old metadata
	var data []byte
	err := c.Tx.QueryRowContext(ctx, takeDebounced.of(c), r.job.name, r.d.Debounce).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err == nil {
		err = channel.UnmarshalJSON(data, &old)
	}
	if err != nil {
		return err
	}
	r.meta.Since = old.Origo.Since
	if last := r.meta.Since.Add(r.d.maxWait); r.d.maxWait > 0 && r.d.At.After(last) {
		r.d.At = last
	}
	return nil
}

func (r ready) params() (river.InsertManyParams, error) {
	opts := &river.InsertOpts{MaxAttempts: r.job.attempts, Priority: r.job.priority, Queue: r.d.Queue, ScheduledAt: r.d.At}
	if len(r.meta.Chain) > 0 || r.meta.Batch != "" || r.meta.Debounce != nil {
		data, err := channel.MarshalJSON(metadata{r.meta})
		if err != nil {
			return river.InsertManyParams{}, fmt.Errorf("queue: job %q: %w", r.job.name, err)
		}
		opts.Metadata = data
	}
	var args river.JobArgs = payload{r.job.name, r.data}
	if r.d.Unique {
		opts.UniqueOpts = river.UniqueOpts{ByArgs: true, ByPeriod: r.d.Within}
		if r.d.Within == 0 {
			opts.UniqueOpts.ByState = []rivertype.JobState{
				rivertype.JobStateAvailable, rivertype.JobStatePending, rivertype.JobStateRetryable,
				rivertype.JobStateRunning, rivertype.JobStateScheduled,
			}
		}
		if r.d.Key != "" {
			args = keyed{payload{r.job.name, r.data}, r.d.Key}
		}
	}
	return river.InsertManyParams{Args: args, InsertOpts: opts}, nil
}

// uniqueField is the input member that keyed adds, so no job's input can have it.
const uniqueField = "$unique"

// keyed is a payload whose uniqueness is that of Key, stored as a member of the input
// that payload removes when it is read.
type keyed struct {
	payload
	Key string `json:"$unique" river:"unique"`
}

func (k keyed) MarshalJSON() ([]byte, error) {
	var fields map[string]jsontext.Value
	if err := channel.UnmarshalJSON(k.data, &fields); err != nil {
		return nil, err
	}
	key, err := channel.MarshalJSON(k.Key)
	if err != nil {
		return nil, err
	}
	fields[uniqueField] = key
	return channel.MarshalJSON(fields)
}

func (p *payload) UnmarshalJSON(b []byte) error {
	p.data = slices.Clone(b)
	var fields map[string]jsontext.Value
	if err := channel.UnmarshalJSON(b, &fields); err != nil {
		return err
	}
	if _, ok := fields[uniqueField]; !ok {
		return nil
	}
	delete(fields, uniqueField)
	var err error
	p.data, err = channel.MarshalJSON(fields)
	return err
}
