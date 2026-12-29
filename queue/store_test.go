package queue_test

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"io"
	"log/slog"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/cli"
	"github.com/go-origo/origo/core"
	db "github.com/go-origo/origo/database"
	"github.com/go-origo/origo/queue"
	"github.com/go-origo/origo/queue/queuetest"
)

// memory is the simplest queue.Store, for the tests of the worker.
type memory struct {
	mu     sync.Mutex
	id     int64
	jobs   []*kept // by ID
	unique map[string]holder
	paused map[string]bool // of every known queue
	err    error           // of Settle, while it is set
	late   bool            // Settle does its work before it returns err
}

type kept struct {
	queue.Record
	id             int64
	attempt, lease int
	until          time.Time // of the lease, zero without one
	first          time.Time // the push of the first job this one replaces
	failed         time.Time
	error          string
}

type holder struct {
	id    int64
	until time.Time // zero while the job is there
}

func newMemory() *memory { return &memory{unique: map[string]holder{}, paused: map[string]bool{}} }

func (m *memory) Push(_ context.Context, jobs []queue.Record) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.push(jobs)
	return nil
}

func (m *memory) push(jobs []queue.Record) {
	for _, r := range jobs {
		m.id++
		k := &kept{Record: r, id: m.id, first: time.Now()}
		if !m.take(k) {
			continue
		}
		if r.DebounceKey != "" {
			m.jobs = slices.DeleteFunc(m.jobs, func(old *kept) bool {
				same := old.DebounceKey == r.DebounceKey && old.lease == 0
				if same {
					k.first = old.first
				}
				return same
			})
			if last := k.first.Add(r.DebounceLimit); r.DebounceLimit > 0 && k.At.After(last) {
				k.At = last
			}
		}
		m.know(r.Queue)
		m.jobs = append(m.jobs, k)
	}
}

func (m *memory) know(queue string) {
	if _, ok := m.paused[queue]; !ok {
		m.paused[queue] = false
	}
}

// take makes k the holder of its UniqueKey, unless another job is.
func (m *memory) take(k *kept) bool {
	h, held := m.unique[k.UniqueKey]
	if k.UniqueKey == "" {
		return true
	}
	if held && (h.until.IsZero() || h.until.After(time.Now())) {
		return false
	}
	m.unique[k.UniqueKey] = holder{id: k.id}
	return true
}

func (m *memory) release(k *kept, until time.Time) {
	if m.unique[k.UniqueKey].id != k.id {
		return
	}
	if until.After(time.Now()) {
		m.unique[k.UniqueKey] = holder{k.id, until}
	} else {
		delete(m.unique, k.UniqueKey)
	}
}

func (k *kept) running() bool { return k.until.After(time.Now()) }
func (k *kept) waiting() bool { return k.failed.IsZero() && !k.running() && !k.At.After(time.Now()) }

func (m *memory) Reserve(_ context.Context, name string, limit int, lease time.Duration) ([]queue.Reserved, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.know(name)
	if m.paused[name] {
		return nil, nil
	}
	var due []*kept
	for _, k := range m.jobs {
		if k.Queue == name && k.waiting() {
			due = append(due, k)
		}
	}
	slices.SortFunc(due, func(a, b *kept) int {
		if a.until.IsZero() != b.until.IsZero() {
			return cmp.Compare(btoi(a.until.IsZero()), btoi(b.until.IsZero()))
		}
		return cmp.Or(cmp.Compare(a.Priority, b.Priority), cmp.Compare(a.id, b.id))
	})
	var out []queue.Reserved
	for _, k := range due[:min(limit, len(due))] {
		k.attempt++
		k.lease++
		k.until = time.Now().Add(lease)
		out = append(out, queue.Reserved{
			ID: k.id, Job: k.Job, Queue: k.Queue, Payload: k.Payload, Attempt: k.attempt, Max: k.Max, Lease: strconv.Itoa(k.lease),
		})
	}
	return out, nil
}

func btoi(b bool) int {
	if b {
		return 1
	}
	return 0
}

func (m *memory) held(r queue.Reserved) *kept {
	i := slices.IndexFunc(m.jobs, func(k *kept) bool {
		return k.id == r.ID && !k.until.IsZero() && strconv.Itoa(k.lease) == r.Lease
	})
	if i < 0 {
		return nil
	}
	return m.jobs[i]
}

func (m *memory) Renew(_ context.Context, r queue.Reserved, lease time.Duration) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	k := m.held(r)
	if k != nil {
		k.until = time.Now().Add(lease)
	}
	return k != nil, nil
}

func (m *memory) Settle(_ context.Context, r queue.Reserved, end queue.End) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	k := m.held(r)
	if k == nil || m.err != nil && !m.late {
		return false, m.err
	}
	k.until, k.At, k.error = time.Time{}, end.At, end.Error
	switch end.Outcome {
	case queue.Snoozed:
		k.attempt--
	case queue.Retrying:
	case queue.Failed:
		k.failed = time.Now()
		m.release(k, time.Time{})
	default:
		m.release(k, k.UniqueUntil)
		m.remove(func(o *kept) bool { return o == k })
	}
	m.push(end.Next)
	return m.err == nil, m.err
}

func (m *memory) remove(which func(*kept) bool) (n int64) {
	m.jobs = slices.DeleteFunc(m.jobs, func(k *kept) bool {
		if !which(k) {
			return false
		}
		if n++; k.failed.IsZero() && m.unique[k.UniqueKey].until.IsZero() {
			m.release(k, time.Time{})
		}
		return true
	})
	return n
}

func (m *memory) Sizes(context.Context) ([]queue.Size, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []queue.Size
	for name, paused := range m.paused {
		s := queue.Size{Queue: name, Paused: paused}
		for _, k := range m.jobs {
			switch {
			case k.Queue != name:
			case !k.failed.IsZero():
				s.Failed++
			case k.running():
				s.Running++
			case k.waiting():
				s.Waiting++
			default:
				s.Delayed++
			}
		}
		out = append(out, s)
	}
	return out, nil
}

func (m *memory) Pause(_ context.Context, name string, on bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.paused[name] = on
	return nil
}

func (m *memory) Clear(_ context.Context, name string) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.remove(func(k *kept) bool { return k.Queue == name && k.failed.IsZero() && !k.running() }), nil
}

func (m *memory) Failed(_ context.Context, limit int) ([]queue.FailedJob, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []queue.FailedJob
	for _, k := range m.jobs {
		if !k.failed.IsZero() {
			out = append(out, queue.FailedJob{ID: k.id, Job: k.Job, Queue: k.Queue, Attempts: k.attempt, FailedAt: k.failed, Error: k.error})
		}
	}
	slices.SortFunc(out, func(a, b queue.FailedJob) int { return b.FailedAt.Compare(a.FailedAt) })
	return out[:min(limit, len(out))], nil
}

func (m *memory) Retry(_ context.Context, id int64) (out queue.RetryOutput, _ error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, k := range m.jobs {
		if k.failed.IsZero() || id != 0 && k.id != id {
			continue
		}
		if !m.take(k) {
			out.Skipped++
			continue
		}
		k.failed, k.Max = time.Time{}, max(k.Max, k.attempt+1)
		out.Retried++
	}
	return out, nil
}

func (m *memory) Forget(_ context.Context, id int64) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.remove(func(k *kept) bool { return k.id == id && !k.failed.IsZero() }) > 0, nil
}

func (m *memory) Flush(_ context.Context, olderThan time.Duration) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.remove(func(k *kept) bool { return !k.failed.IsZero() && time.Since(k.failed) >= olderThan }), nil
}

func TestMemoryStore(t *testing.T) {
	queuetest.Run(t, func(*testing.T) queue.Store { return newMemory() })
}

// onEvery is onEach, and the same test on a Store.
func onEvery(t *testing.T, test func(t *testing.T, on target)) {
	onEach(t, test)
	t.Run("store", func(t *testing.T) {
		t.Parallel()
		test(t, onStore(t, newMemory()))
	})
}

func onStore(t *testing.T, s queue.Store) target {
	on := onSQLite(t)
	on.store = s
	return on
}

// stored counts the jobs that are waiting, delayed or running.
func stored(ctx context.Context, t *testing.T) (n int64) {
	t.Helper()
	sizes, err := queue.Sizes(ctx)
	if err != nil {
		t.Error(err)
	}
	for _, s := range sizes {
		n += s.Waiting + s.Delayed + s.Running
	}
	return n
}

// outcomes logs those of queue.Processed.
func outcomes(l *trace) func(*core.App) {
	return func(a *core.App) {
		a.ON(queue.Processed).Command(func(_ context.Context, r queue.Result) (core.NoOutput, core.NoErrors) {
			l.add(r.Attempt.Job + " " + string(r.Outcome))
			return core.NoOutput{}, nil
		})
	}
}

func TestStoreWaitsForTheCommit(t *testing.T) {
	h := start(t, onStore(t, newMemory()), true, func(a *core.App) { a.QUEUE("emails.welcome").Command(nop) })
	h.must(func(ctx context.Context) error {
		dispatch := func(ctx context.Context) error {
			err := welcomeJob.Dispatch(ctx, welcome{UserID: 1})
			if n := stored(ctx, t); n != 0 {
				t.Errorf("%d jobs before the commit", n)
			}
			return err
		}
		boom := errors.New("boom")
		if err := db.Transaction(ctx, func(ctx context.Context) error { return errors.Join(dispatch(ctx), boom) }); !errors.Is(err, boom) {
			t.Errorf("rollback = %v", err)
		}
		if err := db.Transaction(db.Connection(ctx, "other"), dispatch); err == nil || !strings.Contains(err.Error(), "another connection") {
			t.Errorf("Dispatch in another connection's transaction = %v", err)
		}
		if n := stored(ctx, t); n != 0 {
			t.Errorf("%d jobs after the rollback", n)
		}
		err := db.Transaction(ctx, dispatch)
		if n := stored(ctx, t); n != 1 {
			t.Errorf("%d jobs after the commit", n)
		}
		return err
	})
}

func TestStoreHasNoBatches(t *testing.T) {
	h := start(t, onStore(t, newMemory()), false, steps(&trace{}, nil))
	h.must(func(ctx context.Context) error {
		_, err := queue.Batch{Jobs: []queue.Pending{stepJob.With(step{Name: "a"})}}.Dispatch(ctx)
		if !errors.Is(err, errors.ErrUnsupported) || !strings.Contains(err.Error(), "QUEUE_DRIVER=database") || stored(ctx, t) != 0 {
			t.Errorf("Batch.Dispatch = %v", err)
		}
		if _, err := queue.FindBatch(ctx, "x"); !errors.Is(err, queue.ErrNoBatch) {
			t.Errorf("FindBatch = %v", err)
		}
		return nil
	})
	if out, err := h.cli("queue:flush", "--yes"); err != nil {
		t.Errorf("queue:flush = %s, %v", out, err)
	}
}

// TestStoreLeaseIsRenewed: a job may run longer than its lease, without a second worker.
func TestStoreLeaseIsRenewed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var runs atomic.Int64
		m := newMemory()
		h := start(t, onStore(t, m), false, func(a *core.App) {
			a.QUEUE("step", queue.Timeout(queue.NoTimeout)).Command(func(ctx context.Context, _ step) (core.NoOutput, core.NoErrors) {
				runs.Add(1)
				time.Sleep(10 * time.Minute)
				return core.NoOutput{}, ctx.Err()
			})
		})
		h.must(func(ctx context.Context) error { return stepJob.Dispatch(ctx, step{}) })
		if _, err := h.cli("queue:work", "--stop-when-empty"); err != nil {
			t.Error(err)
		}
		h.must(func(ctx context.Context) error {
			if n := stored(ctx, t); n != 0 || runs.Load() != 1 {
				t.Errorf("%d jobs left after %d runs", n, runs.Load())
			}
			return nil
		})
	})
}

// TestStoreLostWorkers: what happens to the jobs of workers that die, or come too late.
func TestStoreLostWorkers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var l trace
		m := newMemory()
		h := start(t, onStore(t, m), false, func(a *core.App) {
			a.QUEUE("step", queue.Attempts(2), queue.OnFailure(func(_ context.Context, in step, err error) error {
				l.add("gave up " + in.Name + ": " + err.Error())
				return nil
			})).Command(func(ctx context.Context, in step) (core.NoOutput, core.NoErrors) {
				l.add(in.Name)
				if in.Name == "late" { // as after a long pause of this process
					m.mu.Lock()
					m.jobs[0].lease++
					m.mu.Unlock()
				}
				return core.NoOutput{}, nil
			})
			outcomes(&l)(a)
		})
		die := func() {
			if jobs, err := m.Reserve(t.Context(), "default", 1, time.Minute); len(jobs) != 1 || err != nil {
				t.Fatalf("Reserve = %+v, %v", jobs, err)
			}
			time.Sleep(time.Minute)
		}
		work := func() {
			if _, err := h.cli("queue:work", "--stop-when-empty"); err != nil {
				t.Error(err)
			}
		}
		h.must(func(ctx context.Context) error { return stepJob.Dispatch(ctx, step{Name: "a"}) })
		die()
		work()
		l.want(t, "a", "step succeeded")

		l = trace{}
		h.must(func(ctx context.Context) error { return stepJob.Dispatch(ctx, step{Name: "b"}) })
		die()
		die()
		work()
		l.want(t, "gave up b: queue: no attempt is left, and how the last one ended was not stored", "step failed")

		l = trace{}
		h.must(func(ctx context.Context) error {
			m.remove(func(*kept) bool { return true })
			return queue.Chain(stepJob.With(step{Name: "late"}), stepJob.With(step{Name: "never"})).Dispatch(ctx)
		})
		if _, err := h.cli("queue:work", "--max-jobs=1"); err != nil {
			t.Error(err)
		}
		l.want(t, "late", "step snoozed")
	})
}

// TestStoreIsDownForAMoment: a short outage when a job ends changes nothing, whether the
// store had done its work or not.
func TestStoreIsDownForAMoment(t *testing.T) {
	for _, late := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			var l trace
			m := newMemory()
			m.late = late
			h := start(t, onStore(t, m), false, func(a *core.App) {
				a.QUEUE("step", queue.Attempts(1), queue.OnFailure(func(_ context.Context, in step, err error) error {
					l.add("gave up " + in.Name + ": " + err.Error())
					return nil
				})).Command(func(_ context.Context, in step) (core.NoOutput, core.NoErrors) {
					l.add(in.Name)
					down := func(err error) { m.mu.Lock(); m.err = err; m.mu.Unlock() }
					down(errors.New("the server restarts"))
					time.AfterFunc(5*time.Second, func() { down(nil) })
					if in.Fail {
						return core.NoOutput{}, errors.New("broken")
					}
					return core.NoOutput{}, nil
				})
				outcomes(&l)(a)
			})
			h.must(func(ctx context.Context) error {
				return queue.Chain(stepJob.With(step{Name: "a"}), stepJob.With(step{Name: "b", Fail: true})).Dispatch(ctx)
			})
			if _, err := h.cli("queue:work", "--stop-when-empty"); err != nil {
				t.Error(err)
			}
			slices.Sort(l.log) // the next job may start before the answer about the last one
			l.want(t, "a", "b", "gave up b: broken", "step failed", "step succeeded")
		})
	}
}

// TestStoreJobEndsItsGoroutine: a job that does so runs again, once its lease ends.
func TestStoreJobEndsItsGoroutine(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var l trace
		h := start(t, onStore(t, newMemory()), false, func(a *core.App) {
			a.QUEUE("step").Command(func(ctx context.Context, _ step) (core.NoOutput, core.NoErrors) {
				if at, _ := queue.AttemptOf(ctx); at.Number == 1 {
					l.add("exit")
					runtime.Goexit()
				}
				l.add("run")
				return core.NoOutput{}, nil
			})
		})
		h.must(func(ctx context.Context) error { return stepJob.Dispatch(ctx, step{}) })
		if _, err := h.cli("queue:work", "--stop-when-empty"); err != nil {
			t.Error(err)
		}
		l.want(t, "exit", "run")
	})
}

// TestStoreFailsToSettle: a job whose end could not be stored runs again.
func TestStoreFailsToSettle(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var l trace
		m := newMemory()
		m.err = errors.New("the server is down")
		h := start(t, onStore(t, m), false, func(a *core.App) {
			steps(&l, nil)(a)
			a.QUEUE("other").Command(nop)
			outcomes(&l)(a)
		})
		h.must(func(ctx context.Context) error {
			return queue.Chain(queue.Job[welcome]("other").With(welcome{UserID: 1}), stepJob.With(step{Name: "next"})).Dispatch(ctx)
		})
		if _, err := h.cli("queue:work", "--max-jobs=1"); err != nil {
			t.Error(err)
		}
		m.mu.Lock()
		m.err = nil
		m.mu.Unlock()
		if _, err := h.cli("queue:work", "--stop-when-empty"); err != nil {
			t.Error(err)
		}
		l.want(t, "other retrying", "other succeeded", "next", "step succeeded")
	})
}

func TestStoreUnknownJobsWait(t *testing.T) {
	var l trace
	m := newMemory()
	h := start(t, onStore(t, m), false, steps(&l, nil))
	h.must(func(ctx context.Context) error {
		return errors.Join(
			m.Push(ctx, []queue.Record{{Job: "newer", Queue: "default", Payload: []byte("{}"), Priority: 1, Max: 1}}),
			stepJob.Dispatch(ctx, step{Name: "a"}),
		)
	})
	if _, err := h.cli("queue:work", "--stop-when-empty"); err != nil {
		t.Fatal(err)
	}
	l.want(t, "a")
	if len(m.jobs) != 1 || m.jobs[0].attempt != 0 || m.jobs[0].At.Before(time.Now()) {
		t.Errorf("the unknown job is %+v", m.jobs)
	}
}

// TestStoreRecordsAStep: queuetest records one job of a chain, and the store has the rest.
func TestStoreRecordsAStep(t *testing.T) {
	var l trace
	o := options(nil, func(a *core.App) {
		steps(&l, nil)(a)
		a.QUEUE("emails.welcome").Command(nop)
		queue.Register(a)
	})
	o.Channels = append(o.Channels, cli.New(cli.Config{Out: io.Discard}))
	m := newMemory()
	o.Configure = func(cfg *origo.Config, _ *origo.Env) { origo.Section[queue.Config](cfg).Store = m }
	o, jobs := queuetest.Isolate(o, welcomeJob)
	if err := call(t, o, func(ctx context.Context) error {
		return queue.Chain(stepJob.With(step{Name: "a"}), welcomeJob.With(welcome{UserID: 7})).Dispatch(ctx)
	}); err != nil {
		t.Fatal(err)
	}
	o.Channels = []core.Channel{queue.New(), cli.New(cli.Config{Out: io.Discard})}
	app, err := origo.New(o)
	if err != nil {
		t.Fatal(err)
	}
	if err := app.Exec(t.Context(), "queue:work", "--stop-when-empty"); err != nil {
		t.Fatal(err)
	}
	l.want(t, "a")
	if got := jobs.Jobs(); len(got) != 1 || got[0].Job != welcomeJob.Name() || len(m.jobs) != 0 {
		t.Errorf("recorded %+v, stored %+v", got, m.jobs)
	}
}

// closing is a store that its driver owns.
type closing struct {
	*memory
	closed *bool
}

func (c closing) Close() error { *c.closed = true; return nil }

func TestDrivers(t *testing.T) {
	closed := false
	driver := queue.Driver{
		Name: "nats",
		Validate: func(url string) error {
			if url != "nats://host" {
				return errors.New("use nats://host")
			}
			return nil
		},
		Open: func(url, prefix string) (queue.Store, error) {
			if url != "nats://host" || prefix != "app:" {
				t.Errorf("Open(%q, %q)", url, prefix)
			}
			return closing{newMemory(), &closed}, nil
		},
	}
	with := func(env map[string]string) origo.Options[core.App] {
		o := options(env, nil)
		o.Configure = func(cfg *origo.Config, _ *origo.Env) {
			origo.Section[queue.Config](cfg).Drivers = []queue.Driver{driver}
		}
		return o
	}
	for want, env := range map[string]map[string]string{
		"QUEUE_DRIVER is nats but QUEUE_URL is not set": {"QUEUE_DRIVER": "nats"},
		"QUEUE_URL: use nats://host":                    {"QUEUE_DRIVER": "nats", "QUEUE_URL": "nats://ada:s3cret@host"},
		"QUEUE_DRIVER is unknown":                       {"QUEUE_DRIVER": "s3cret", "QUEUE_URL": "nats://host"},
	} {
		_, err := origo.New(with(env))
		if err == nil || !strings.Contains(err.Error(), want) || strings.Contains(err.Error(), "s3cret") {
			t.Errorf("New(%v) = %v, want %q", env, err, want)
		}
	}
	env := map[string]string{"QUEUE_DRIVER": "nats", "QUEUE_URL": "nats://host", "QUEUE_PREFIX": "app:"}
	app, err := origo.New(with(env))
	if err != nil {
		t.Fatal(err)
	}
	if err := app.Close(t.Context()); err != nil || !closed {
		t.Errorf("Close = %v, closed the store: %v", err, closed)
	}
	for want, e := range map[string]map[string]string{
		"queue (nats":                 {"QUEUE_DRIVER": "nats", "QUEUE_URL": "nats://host", "QUEUE_PREFIX": "app:"},
		"but QUEUE_DRIVER is not, so": {"QUEUE_URL": "nats://host"},
	} {
		var stdout, stderr strings.Builder
		origo.Builtin(with(e), []string{"about"}, &stdout, &stderr)
		origo.Builtin(with(e), []string{"deploy:check"}, &stdout, &stderr)
		if !strings.Contains(stdout.String(), want) {
			t.Errorf("%v lacks %q:\n%s%s", e, want, &stdout, &stderr)
		}
		if e["QUEUE_PREFIX"] != "" && strings.Contains(stdout.String(), "deploy-module: queue") {
			t.Errorf("%v has a warning:\n%s", e, &stdout)
		}
	}
}

// TestPrefixWarning: a worker and deploy:check say that apps may run each other's jobs.
func TestPrefixWarning(t *testing.T) {
	old := slog.Default()
	t.Cleanup(func() { slog.SetDefault(old) })
	for prefix, want := range map[string]int{"": 1, "app:": 0} {
		o := options(map[string]string{"QUEUE_DRIVER": "memory", "QUEUE_URL": "memory://", "QUEUE_PREFIX": prefix}, func(a *core.App) {
			a.QUEUE("emails.welcome").Command(nop)
			queue.Register(a)
		})
		o.Channels = append(o.Channels, cli.New(cli.Config{Out: io.Discard}))
		o.Configure = func(cfg *origo.Config, _ *origo.Env) {
			origo.Section[queue.Config](cfg).Drivers = []queue.Driver{{
				Name: "memory",
				Open: func(string, string) (queue.Store, error) { return newMemory(), nil },
			}}
		}
		var out bytes.Buffer
		slog.SetDefault(slog.New(slog.NewTextHandler(&out, nil)))
		app, err := origo.New(o)
		if err != nil {
			t.Fatal(err)
		}
		err = app.Exec(t.Context(), "queue:work", "--stop-when-empty")
		if n := strings.Count(out.String(), "QUEUE_PREFIX is not set"); err != nil || n != want {
			t.Errorf("QUEUE_PREFIX=%q: %d warnings, %v\n%s", prefix, n, err, &out)
		}
		var stdout, stderr strings.Builder
		origo.Builtin(o, []string{"deploy:check"}, &stdout, &stderr)
		if n := strings.Count(stdout.String(), "deploy-module: queue: QUEUE_PREFIX is not set"); n != want {
			t.Errorf("QUEUE_PREFIX=%q: deploy:check has %d warnings\n%s%s", prefix, n, &stdout, &stderr)
		}
	}
}
