package queue_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/core"
	db "github.com/go-origo/origo/database"
	"github.com/go-origo/origo/queue"
	"github.com/go-origo/origo/queue/queuetest"
)

// trace records what jobs did, in order.
type trace struct {
	mu  sync.Mutex
	log []string
}

func (l *trace) add(s string) { l.mu.Lock(); defer l.mu.Unlock(); l.log = append(l.log, s) }
func (l *trace) all() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.log)
}
func (l *trace) count(s string) int {
	n := 0
	for _, x := range l.all() {
		if x == s {
			n++
		}
	}
	return n
}

type step struct {
	Name string `json:"name"`
	Fail bool   `json:"fail,omitzero"`
}

var stepJob = queue.Job[step]("step")

// steps binds a job that logs its name, and fails while broken.
func steps(l *trace, broken *atomic.Bool) func(*core.App) {
	return func(a *core.App) {
		a.Queue("step", queue.Attempts(1)).Command(func(_ context.Context, in step) (core.NoOutput, core.NoErrors) {
			if in.Fail && (broken == nil || broken.Load()) {
				l.add(in.Name + " failed")
				return core.NoOutput{}, errors.New("broken")
			}
			l.add(in.Name)
			return core.NoOutput{}, nil
		})
	}
}

type tooMany struct {
	core.Limited[tooMany] `message:"slow down"`
	After                 int `http:"header=Retry-After"`
}

func TestAttemptsAndHooks(t *testing.T) { onEvery(t, testAttemptsAndHooks) }

func testAttemptsAndHooks(t *testing.T, on target) {
	var l trace
	var limited atomic.Bool
	limited.Store(true)
	h := start(t, on, true, func(a *core.App) {
		hook := queue.OnFailure(func(ctx context.Context, in welcome, err error) error {
			at, ok := queue.AttemptOf(ctx)
			if !ok || at.Number != 2 || at.Max != 2 || at.Job != "emails.welcome" || at.ID == 0 || in.UserID != 7 || err.Error() != "smtp is down" {
				t.Errorf("OnFailure(%+v, %v) in %+v", in, err, at)
			}
			l.add("gave up")
			panic("only logged")
		})
		a.Queue("emails.welcome", queue.Attempts(2), queue.Backoff(0), hook).
			Command(func(context.Context, welcome) (core.NoOutput, core.NoErrors) {
				l.add("run")
				return core.NoOutput{}, errors.New("smtp is down")
			})
		a.Queue("limited", queue.Attempts(1)).Command(func(context.Context, core.NoInput) (core.NoOutput, core.Err[tooMany]) {
			if limited.Swap(false) {
				return core.NoOutput{}, tooMany{After: 1}
			}
			l.add("within the limit")
			return core.NoOutput{}, nil
		})
		a.On(queue.Processed).Command(func(_ context.Context, r queue.Result) (core.NoOutput, core.NoErrors) {
			l.add(r.Attempt.Job + " " + string(r.Outcome))
			return core.NoOutput{}, nil
		})
	})
	h.must(func(ctx context.Context) error {
		if _, ok := queue.AttemptOf(ctx); ok {
			t.Error("AttemptOf outside a job")
		}
		return errors.Join(welcomeJob.Dispatch(ctx, welcome{UserID: 7}), queue.Job[core.NoInput]("limited").Dispatch(ctx, core.NoInput{}))
	})
	h.serve()
	eventually(t, "both jobs", func() bool { return l.count("emails.welcome failed") == 1 && l.count("limited succeeded") == 1 })
	for want, n := range map[string]int{"run": 2, "gave up": 1, "emails.welcome retrying": 1, "limited snoozed": 1, "within the limit": 1} {
		if l.count(want) != n {
			t.Errorf("%q happened %d times, want %d: %q", want, l.count(want), n, l.all())
		}
	}
}

type closed struct{ core.Conflict[closed] }

// Only an error that ends a job is reported, once, and only when the job does not declare it.
func TestFailuresAreReported(t *testing.T) { onEvery(t, testFailuresAreReported) }

func testFailuresAreReported(t *testing.T, on target) {
	var l trace
	errSMTP := errors.New("smtp is down")
	h := start(t, on, true, func(a *core.App) {
		a.Queue("fails", queue.Attempts(2), queue.Backoff(0)).Command(func(context.Context, core.NoInput) (core.NoOutput, core.NoErrors) {
			return core.NoOutput{}, fmt.Errorf("send: %w", errSMTP)
		})
		a.Queue("crashes", queue.Attempts(1)).Command(func(context.Context, core.NoInput) (core.NoOutput, core.NoErrors) { panic("boom") })
		a.Queue("discards").Command(func(context.Context, core.NoInput) (core.NoOutput, core.NoErrors) {
			return core.NoOutput{}, queue.Discard(errSMTP)
		})
		a.Queue("recovers", queue.Attempts(2), queue.Backoff(0)).Command(func(ctx context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
			if at, _ := queue.AttemptOf(ctx); at.Number == 1 {
				return core.NoOutput{}, errSMTP
			}
			return core.NoOutput{}, nil
		})
		a.Queue("declares", queue.Attempts(1)).Command(func(context.Context, core.NoInput) (core.NoOutput, core.Err[closed]) {
			return core.NoOutput{}, closed{}
		})
		a.On(queue.Processed).Command(func(_ context.Context, r queue.Result) (core.NoOutput, core.NoErrors) {
			if r.Outcome != queue.Retrying {
				l.add(r.Attempt.Job)
			}
			return core.NoOutput{}, nil
		})
	})
	jobs := []string{"fails", "crashes", "discards", "recovers", "declares"}
	h.must(func(ctx context.Context) (err error) {
		for _, name := range jobs {
			err = errors.Join(err, queue.Job[core.NoInput](name).Dispatch(ctx, core.NoInput{}))
		}
		return err
	})
	h.serve()
	eventually(t, "the jobs", func() bool { return len(l.all()) == len(jobs) })

	got := map[string]jobReport{}
	for _, r := range h.reports() {
		if _, twice := got[r.at.Job]; twice {
			t.Errorf("%s was reported twice", r.at.Job)
		}
		got[r.at.Job] = r
	}
	if r := got["fails"]; !errors.Is(r.err, errSMTP) || r.at.Number != 2 {
		t.Errorf("fails: reported %v at attempt %d, want the last one", r.err, r.at.Number)
	}
	if p, ok := errors.AsType[*core.PanicError](got["crashes"].err); !ok || p.Value != "boom" {
		t.Errorf("crashes: reported %v, want the panic", got["crashes"].err)
	}
	if !errors.Is(got["discards"].err, errSMTP) || len(got) != 3 {
		t.Errorf("reported %v, want only the errors that ended a job", got)
	}
}

func TestReportFirstFailure(t *testing.T) { onEvery(t, testReportFirstFailure) }

func testReportFirstFailure(t *testing.T, on target) {
	var l trace
	h := start(t, on, true, func(a *core.App) {
		a.Queue("fails", queue.Attempts(3), queue.Backoff(0)).Command(func(context.Context, core.NoInput) (core.NoOutput, core.NoErrors) {
			return core.NoOutput{}, errors.New("smtp is down")
		})
		a.Queue("declares", queue.Attempts(2), queue.Backoff(0)).Command(func(context.Context, core.NoInput) (core.NoOutput, core.Err[closed]) {
			return core.NoOutput{}, closed{}
		})
		a.On(queue.Processed).Command(func(_ context.Context, r queue.Result) (core.NoOutput, core.NoErrors) {
			if r.Outcome == queue.Failed {
				l.add(r.Attempt.Job)
			}
			return core.NoOutput{}, nil
		})
	}, "QUEUE_REPORT_FIRST_FAILURE=true")
	h.must(func(ctx context.Context) error {
		return errors.Join(queue.Job[core.NoInput]("fails").Dispatch(ctx, core.NoInput{}), queue.Job[core.NoInput]("declares").Dispatch(ctx, core.NoInput{}))
	})
	h.serve()
	// A worker of a store puts the job back before it reports the error, so another one can
	// run and report the last attempt first.
	eventually(t, "the jobs", func() bool { return len(l.all()) == 2 && len(h.reports()) >= 2 })
	var got []string
	for _, r := range h.reports() {
		got = append(got, fmt.Sprint(r.at.Job, " ", r.at.Number))
	}
	slices.Sort(got)
	if want := []string{"fails 1", "fails 3"}; !slices.Equal(got, want) {
		t.Errorf("reported %q, want %q", got, want)
	}
}

// broken is an error that panics when it is nil inside, which is easy to return by mistake.
type broken struct{ text string }

func (b *broken) Error() string { return b.text }

func TestJobsThatPanic(t *testing.T) { onEvery(t, testJobsThatPanic) }

// testJobsThatPanic: a job that breaks in a way the framework does not expect fails like
// any other, and the process works on.
func testJobsThatPanic(t *testing.T, on target) {
	var l trace
	h := start(t, on, true, func(a *core.App) {
		steps(&l, nil)(a)
		breaks := func(name, text string, run func(context.Context, core.NoInput) (core.NoOutput, core.NoErrors)) {
			a.Queue(name, queue.Attempts(2), queue.Backoff(0), queue.OnFailure(func(_ context.Context, _ core.NoInput, err error) error {
				if !strings.Contains(err.Error(), text) {
					t.Errorf("OnFailure of %s = %v, want %q", name, err, text)
				}
				l.add(name + " gave up")
				return nil
			})).Command(run)
		}
		breaks("nil", "*queue_test.broken", func(context.Context, core.NoInput) (core.NoOutput, core.NoErrors) {
			var b *broken
			return core.NoOutput{}, b
		})
		breaks("abort", "abort Handler", func(context.Context, core.NoInput) (core.NoOutput, core.NoErrors) {
			panic(http.ErrAbortHandler)
		})
		outcomes(&l)(a)
	})
	h.must(func(ctx context.Context) error {
		return errors.Join(
			queue.Job[core.NoInput]("nil").Dispatch(ctx, core.NoInput{}),
			queue.Job[core.NoInput]("abort").Dispatch(ctx, core.NoInput{}),
		)
	})
	h.serve()
	eventually(t, "both jobs", func() bool { return l.count("nil failed") == 1 && l.count("abort failed") == 1 })
	h.must(func(ctx context.Context) error { return stepJob.Dispatch(ctx, step{Name: "after"}) })
	eventually(t, "the job after them", func() bool { return l.count("after") == 1 })
	for _, want := range []string{"nil retrying", "abort retrying", "nil gave up", "abort gave up"} {
		if l.count(want) != 1 {
			t.Errorf("%q happened %d times: %q", want, l.count(want), l.all())
		}
	}
}

func TestDispatchManyAndUniqueBy(t *testing.T) { onEvery(t, testDispatchManyAndUniqueBy) }

func testDispatchManyAndUniqueBy(t *testing.T, on target) {
	h := start(t, on, true, func(a *core.App) { a.Queue("emails.welcome").Command(nop) })
	count := func(ctx context.Context, want int64) {
		t.Helper()
		if n := stored(ctx, t); n != want {
			t.Errorf("%d jobs, want %d", n, want)
		}
	}
	h.must(func(ctx context.Context) error {
		many := func(ids ...int) []welcome {
			var out []welcome
			for _, id := range ids {
				out = append(out, welcome{UserID: id})
			}
			return out
		}
		if err := welcomeJob.DispatchMany(ctx, many(1, 0)); err == nil {
			t.Error("DispatchMany accepted an invalid input")
		}
		count(ctx, 0)
		err := errors.Join(
			welcomeJob.DispatchMany(ctx, nil),
			welcomeJob.DispatchMany(ctx, many(1, 2, 2)),
		)
		count(ctx, 3)
		err = errors.Join(err, welcomeJob.DispatchMany(ctx, many(8, 8, 9), queue.Unique()))
		count(ctx, 5)
		err = errors.Join(err,
			welcomeJob.Dispatch(ctx, welcome{UserID: 10}, queue.UniqueBy("team-1")),
			welcomeJob.Dispatch(ctx, welcome{UserID: 11}, queue.UniqueBy("team-1")),
			welcomeJob.Dispatch(ctx, welcome{UserID: 11}, queue.UniqueBy("team-2"), queue.UniqueFor(time.Hour)),
		)
		count(ctx, 7)
		return err
	})
	h.serve("queue:work", "--stop-when-empty")
	h.must(func(ctx context.Context) error {
		eventually(t, "every job", func() bool {
			sizes, err := queue.Sizes(ctx)
			return err == nil && len(sizes) == 1 && sizes[0].Waiting+sizes[0].Running == 0
		})
		return nil
	})
	if out, err := h.cli("queue:failed"); err != nil || strings.Contains(out, `"id"`) {
		t.Errorf("queue:failed = %s, %v", out, err)
	}
}

func TestDebounce(t *testing.T) { onEvery(t, testDebounce) }

func testDebounce(t *testing.T, on target) {
	var l trace
	h := start(t, on, true, steps(&l, nil))
	h.must(func(ctx context.Context) error {
		for _, name := range []string{"a1", "a2", "a3"} {
			if err := stepJob.Dispatch(ctx, step{Name: name}, queue.Debounce("a", 500*time.Millisecond, 0)); err != nil {
				return err
			}
		}
		err := errors.Join(
			stepJob.Dispatch(ctx, step{Name: "b"}, queue.Debounce("b", 100*time.Millisecond, 0)),
			// The first c caps the second at 100ms, not an hour.
			stepJob.Dispatch(ctx, step{Name: "c1"}, queue.Debounce("c", time.Hour, 100*time.Millisecond)),
			stepJob.Dispatch(ctx, step{Name: "c2"}, queue.Debounce("c", time.Hour, 100*time.Millisecond)),
		)
		if db.Transaction(ctx, func(ctx context.Context) error {
			return errors.Join(stepJob.Dispatch(ctx, step{Name: "rolled back"}, queue.Debounce("a", time.Second, 0)), errors.New("undo"))
		}) == nil {
			t.Error("the transaction committed")
		}
		if stepJob.Dispatch(ctx, step{}, queue.Debounce("", 0, 0)) == nil || stepJob.Dispatch(ctx, step{}, queue.Unique(), queue.Debounce("", 1, 0)) == nil {
			t.Error("a wrong Debounce was accepted")
		}
		return err
	})
	h.serve()
	eventually(t, "the last of each", func() bool { return len(l.all()) >= 3 })
	time.Sleep(300 * time.Millisecond)
	got := l.all()
	slices.Sort(got)
	if !slices.Equal(got, []string{"a3", "b", "c2"}) {
		t.Errorf("ran %q", got)
	}
}

func TestChain(t *testing.T) { onEvery(t, testChain) }

func testChain(t *testing.T, on target) {
	var l trace
	var broken atomic.Bool
	broken.Store(true)
	h := start(t, on, true, steps(&l, &broken))
	h.must(func(ctx context.Context) error {
		if err := queue.Chain(stepJob.With(step{Name: "x"}), queue.Job[step]("nope").With(step{})).Dispatch(ctx); err == nil {
			t.Error("a chain with an unknown job was accepted")
		}
		if err := queue.Chain(stepJob.With(step{Name: "x"}), stepJob.With(step{}, queue.Unique())).Dispatch(ctx); err == nil {
			t.Error("a unique second job was accepted")
		}
		return queue.Chain(
			stepJob.With(step{Name: "one"}, queue.Unique()),
			stepJob.With(step{Name: "two", Fail: true}),
			stepJob.With(step{Name: "three"}, queue.Delay(100*time.Millisecond)),
		).Dispatch(ctx)
	})
	h.serve()
	eventually(t, "the failure", func() bool {
		out, _ := h.cli("queue:failed")
		return strings.Contains(out, `"id"`)
	})
	if got := l.all(); !slices.Equal(got, []string{"one", "two failed"}) {
		t.Errorf("ran %q", got)
	}
	broken.Store(false)
	if out, err := h.cli("queue:retry", "--all"); err != nil || !strings.Contains(out, `"retried": 1`) {
		t.Errorf("queue:retry = %s, %v", out, err)
	}
	eventually(t, "the rest of the chain", func() bool { return l.count("three") == 1 })
	if got := l.all(); !slices.Equal(got, []string{"one", "two failed", "two", "three"}) {
		t.Errorf("ran %q", got)
	}
}

func TestBatch(t *testing.T) { onEach(t, testBatch) }

func testBatch(t *testing.T, on target) {
	var l trace
	var broken atomic.Bool
	broken.Store(true)
	h := start(t, on, true, steps(&l, &broken))
	dispatch := func(jobs ...queue.Pending) string {
		t.Helper()
		var id string
		h.must(func(ctx context.Context) (err error) {
			id, err = queue.Batch{
				Name: "import", Jobs: jobs,
				Then:    []queue.Pending{stepJob.With(step{Name: "then"})},
				Catch:   []queue.Pending{stepJob.With(step{Name: "catch"})},
				Finally: []queue.Pending{stepJob.With(step{Name: "finally"})},
			}.Dispatch(ctx)
			return err
		})
		return id
	}
	status := func(id string) (b queue.BatchStatus) {
		t.Helper()
		h.must(func(ctx context.Context) (err error) { b, err = queue.FindBatch(ctx, id); return err })
		return b
	}
	first := func() queue.Pending { return stepJob.With(step{Name: "job"}) }

	canceled := dispatch(first(), queue.Chain(first(), first()))
	h.must(func(ctx context.Context) error {
		if err := queue.CancelBatch(ctx, "nope"); !errors.Is(err, queue.ErrNoBatch) {
			t.Errorf("CancelBatch = %v", err)
		}
		return queue.CancelBatch(ctx, canceled)
	})
	h.serve()
	eventually(t, "the canceled batch", func() bool { return l.count("finally") == 1 })
	if b := status(canceled); l.count("job") != 0 || l.count("then") != 0 || b.Pending != 0 || b.CanceledAt.IsZero() || b.FinishedAt.IsZero() {
		t.Errorf("canceled batch: %+v, %q", b, l.all())
	}

	jobs := []queue.Pending{queue.Chain(first(), first())}
	for range 6 {
		jobs = append(jobs, first())
	}
	dispatch(jobs...)
	eventually(t, "the batch", func() bool { return l.count("then") == 1 && l.count("finally") == 2 })
	if l.count("job") != 8 || l.count("catch") != 0 {
		t.Errorf("ran %q", l.all())
	}

	failing := dispatch(first(), stepJob.With(step{Name: "bad", Fail: true}), stepJob.With(step{Name: "bad", Fail: true}))
	eventually(t, "the failed batch", func() bool { return l.count("finally") == 3 && l.count("catch") == 1 })
	if b := status(failing); b.Failed != 2 || b.Pending != 0 || b.Total != 3 || l.count("then") != 1 {
		t.Errorf("failed batch: %+v", b)
	}
	broken.Store(false)
	eventually(t, "both retries", func() bool {
		_, _ = h.cli("queue:retry", "--all")
		return l.count("then") == 2
	})
	time.Sleep(200 * time.Millisecond)
	if b := status(failing); b.Failed != 0 || l.count("finally") != 3 || l.count("catch") != 1 || l.count("bad") != 2 {
		t.Errorf("retried batch: %+v, %q", b, l.all())
	}
}

type paid struct {
	Order int `json:"order"`
}

var orderPaid = core.Event[paid]("orders.paid")

func TestQueuedListener(t *testing.T) { onEach(t, testQueuedListener) }

func testQueuedListener(t *testing.T, on target) {
	var queued, direct atomic.Int64
	h := start(t, on, true, func(a *core.App) {
		a.On(orderPaid).Queue("orders.invoice").Command(func(ctx context.Context, in paid) (core.NoOutput, core.NoErrors) {
			if core.Current(ctx).Channel == "queue" {
				queued.Add(int64(in.Order))
			}
			return core.NoOutput{}, nil
		})
		a.On(orderPaid).Command(func(_ context.Context, in paid) (core.NoOutput, core.NoErrors) {
			direct.Add(int64(in.Order))
			return core.NoOutput{}, nil
		})
	})
	h.must(func(ctx context.Context) error {
		_ = db.Transaction(ctx, func(ctx context.Context) error {
			return errors.Join(orderPaid.Dispatch(ctx, paid{100}), errors.New("undo"))
		})
		return db.Transaction(ctx, func(ctx context.Context) error {
			err := orderPaid.Dispatch(ctx, paid{1})
			if n, _ := db.Table("river_job").Count(ctx); n != 1 || direct.Load() != 0 {
				t.Errorf("%d jobs and %d direct before the commit", n, direct.Load())
			}
			return err
		})
	})
	if queued.Load() != 0 || direct.Load() != 1 {
		t.Errorf("queued %d, direct %d", queued.Load(), direct.Load())
	}
	h.serve()
	eventually(t, "the queued listener", func() bool { return queued.Load() == 1 })
}

func TestMaintenance(t *testing.T) { onEvery(t, testMaintenance) }

func testMaintenance(t *testing.T, on target) {
	var l trace
	var broken atomic.Bool
	broken.Store(true)
	h := start(t, on, true, steps(&l, &broken))
	run := func(want string, args ...string) {
		t.Helper()
		if out, err := h.cli(args...); err != nil || !strings.Contains(out, want) {
			t.Errorf("%q = %s, %v, want %q", args, out, err, want)
		}
	}
	add := func(names ...string) {
		t.Helper()
		h.must(func(ctx context.Context) error {
			var errs []error
			for _, n := range names {
				errs = append(errs, stepJob.Dispatch(ctx, step{Name: n, Fail: strings.HasPrefix(n, "bad")}))
			}
			return errors.Join(errs...)
		})
	}
	if _, err := h.cli("queue:pause", "--queue=default"); err == nil {
		t.Error("an unknown queue was paused")
	}
	for _, args := range [][]string{{"queue:work", "--queue=nope"}, {"queue:work", "--queue=idle"}, {"queue:retry"}, {"queue:retry", "--id=1", "--all"}, {"queue:forget", "--id=1"}} {
		if _, err := h.cli(args...); err == nil {
			t.Errorf("%q succeeded", args)
		}
	}
	add("a", "b", "c", "bad 1", "bad 2")
	run("", "queue:work", "--workers=1", "--max-jobs=2")
	if n := len(l.all()); n < 2 || n == 5 {
		t.Errorf("--max-jobs=2 ran %d jobs", n)
	}
	run("", "queue:work", "--queue=default", "--stop-when-empty")
	if n := len(l.all()); n != 5 {
		t.Errorf("--stop-when-empty left %q", l.all())
	}
	run("", "queue:work", "--max-time=300ms")
	run(`"failed": 2`, "queue:stats")
	run("", "queue:forget", "--id=4")
	run(`"deleted": 0`, "queue:flush", "--older=1h", "--yes")
	run(`"deleted": 1`, "queue:flush", "--yes")

	run("", "queue:pause", "--queue=default")
	run(`"paused": true`, "queue:stats")
	add("later")
	stop := h.serve()
	time.Sleep(500 * time.Millisecond)
	if l.count("later") != 0 {
		t.Error("a paused queue ran a job")
	}
	run("", "queue:resume", "--queue=default")
	eventually(t, "the resumed queue", func() bool { return l.count("later") == 1 })
	stop()
	add("x", "y")
	run(`"deleted": 2`, "queue:clear", "--queue=default", "--yes")
}

func TestRetrySkipsADuplicate(t *testing.T) { onEvery(t, testRetrySkipsADuplicate) }

func testRetrySkipsADuplicate(t *testing.T, on target) {
	h := start(t, on, true, steps(&trace{}, nil))
	add := func() {
		h.must(func(ctx context.Context) error {
			return stepJob.Dispatch(ctx, step{Name: "bad", Fail: true}, queue.Unique())
		})
	}
	add()
	if _, err := h.cli("queue:work", "--stop-when-empty"); err != nil {
		t.Fatal(err)
	}
	add()
	if out, err := h.cli("queue:retry", "--all"); err != nil || !strings.Contains(out, `"skipped": 1`) {
		t.Errorf("queue:retry = %s, %v", out, err)
	}
}

func TestFakeRunsJobs(t *testing.T) {
	var l trace
	o, jobs := queuetest.Isolate(options(nil, func(a *core.App) {
		steps(&l, nil)(a)
		a.Queue("parent").Command(func(ctx context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
			at, _ := queue.AttemptOf(ctx)
			if at.Number == 3 {
				return core.NoOutput{}, queue.Snooze(time.Minute)
			}
			return core.NoOutput{}, stepJob.Dispatch(ctx, step{Name: "child"})
		})
	}))
	parent := queue.Job[core.NoInput]("parent")
	if err := call(t, o, func(ctx context.Context) error {
		id, err := queue.Batch{Jobs: []queue.Pending{stepJob.With(step{Name: "in a batch"})}}.Dispatch(ctx)
		if id == "" || jobs.Jobs()[0].Batch != id {
			t.Errorf("batch %q: %+v", id, jobs.Jobs())
		}
		return errors.Join(err, parent.Dispatch(ctx, core.NoInput{}),
			queue.Chain(stepJob.With(step{Name: "one"}), stepJob.With(step{Name: "two", Fail: true}), stepJob.With(step{Name: "never"})).Dispatch(ctx))
	}); err != nil {
		t.Fatal(err)
	}
	if chain := jobs.Jobs()[2].Chain; len(chain) != 2 || chain[1].Input != (step{Name: "never"}) {
		t.Errorf("chain = %+v", chain)
	}
	if rs := jobs.Drain(t); len(rs) != 5 || rs[4].Outcome != queue.Failed || rs[4].Err == nil {
		t.Errorf("Drain = %+v", rs)
	}
	if got := l.all(); !slices.Equal(got, []string{"in a batch", "one", "child", "two failed"}) {
		t.Errorf("ran %q", got)
	}
	queuetest.AssertCount(t, jobs, 0)
	if r := queuetest.Attempt(t, jobs, parent, core.NoInput{}, 3); r.Outcome != queue.Snoozed || r.Wait != time.Minute {
		t.Errorf("Attempt = %+v", r)
	}
}

func TestFakeOnlySomeJobs(t *testing.T) {
	var l trace
	o, jobs := queuetest.Isolate(options(nil, func(a *core.App) {
		a.Queue("emails.welcome").Command(nop)
		steps(&l, nil)(a)
	}), welcomeJob)
	err := call(t, o, func(ctx context.Context) error {
		if err := welcomeJob.Dispatch(ctx, welcome{UserID: 1}); err != nil {
			t.Error(err)
		}
		return stepJob.Dispatch(ctx, step{Name: "ran"})
	})
	if err != nil || !slices.Equal(l.all(), []string{"ran"}) {
		t.Errorf("the job that is not faked ran %q, %v", l.all(), err)
	}
	queuetest.AssertCount(t, jobs, 1)
}

func (h *harness) exec(query string, args ...any) {
	h.t.Helper()
	h.must(func(ctx context.Context) error { _, err := db.Exec(ctx, query, args...); return err })
}

// batch dispatches a batch of steps with a step for each callback.
func (h *harness) batch(jobs ...step) (id string) {
	h.t.Helper()
	h.must(func(ctx context.Context) (err error) {
		b := queue.Batch{
			Then:    []queue.Pending{stepJob.With(step{Name: "then"})},
			Catch:   []queue.Pending{stepJob.With(step{Name: "catch"})},
			Finally: []queue.Pending{stepJob.With(step{Name: "finally"})},
		}
		for _, j := range jobs {
			b.Jobs = append(b.Jobs, stepJob.With(j))
		}
		id, err = b.Dispatch(ctx)
		return err
	})
	return id
}

func (h *harness) find(id string) (b queue.BatchStatus, err error) {
	h.t.Helper()
	err = h.do(func(ctx context.Context) (err error) { b, err = queue.FindBatch(ctx, id); return err })
	return b, err
}

func TestFailedJobsAreKept(t *testing.T) { onEach(t, testFailedJobsAreKept) }

func testFailedJobsAreKept(t *testing.T, on target) {
	h := start(t, on, true, steps(&trace{}, nil))
	h.must(func(ctx context.Context) error {
		return stepJob.DispatchMany(ctx, []step{{Name: "a", Fail: true}, {Name: "b", Fail: true}})
	})
	if _, err := h.cli("queue:work", "--stop-when-empty"); err != nil {
		t.Fatal(err)
	}
	// One as given up by Work, one as River leaves a job whose worker died, both older
	// than River would keep them by default.
	h.exec("UPDATE river_job SET finalized_at = " + on.ago("8 days") + ", state = CASE WHEN id = 1 THEN 'discarded' ELSE state END")
	h.serve()
	// The cleaner runs as soon as the worker is elected leader, within about 3s.
	for range 30 {
		time.Sleep(200 * time.Millisecond)
		h.must(func(ctx context.Context) error {
			if n, err := db.Table("river_job").Count(ctx); err != nil || n != 2 {
				t.Fatalf("%d failed jobs left, %v", n, err)
			}
			return nil
		})
	}
}

func TestDeletedJobsOfABatch(t *testing.T) { onEach(t, testDeletedJobsOfABatch) }

func testDeletedJobsOfABatch(t *testing.T, on target) {
	var l trace
	h := start(t, on, true, steps(&l, nil))
	run := func(args ...string) {
		t.Helper()
		if _, err := h.cli(args...); err != nil {
			t.Fatalf("%q: %v", args, err)
		}
	}
	// drain runs what is queued, callbacks included.
	drain := func() { run("queue:work", "--stop-when-empty") }
	check := func(id string, pending, failed int, finished bool, then, catch, finally int) {
		t.Helper()
		drain()
		b, err := h.find(id)
		if err != nil || b.Pending != pending || b.Failed != failed || b.FinishedAt.IsZero() == finished {
			t.Errorf("batch: %+v, %v", b, err)
		}
		if l.count("then") != then || l.count("catch") != catch || l.count("finally") != finally {
			t.Errorf("callbacks: %q", l.all())
		}
	}
	discard := func(ids string) {
		h.exec("UPDATE river_job SET state = 'discarded', finalized_at = " + on.ago("2 hours") + " WHERE id IN (" + ids + ")")
	}

	cleared := h.batch(step{Name: "job"}, step{Name: "job"})
	run("queue:clear", "--queue=default", "--yes")
	check(cleared, 0, 2, true, 0, 1, 1)

	retried := h.batch(step{Name: "bad", Fail: true})
	drain()
	run("queue:retry", "--all")
	run("queue:clear", "--queue=default", "--yes")
	check(retried, 0, 1, true, 0, 2, 2)

	l = trace{}
	lost := h.batch(step{Name: "job"}, step{Name: "job"})
	var first int64
	h.must(func(ctx context.Context) error {
		var row struct{ ID int64 }
		err := db.SelectOne(ctx, &row, "SELECT min(id) AS id FROM river_job WHERE state = 'available'")
		first = row.ID
		return err
	})
	discard(fmt.Sprintf("%d, %d", first, first+1))
	run("queue:forget", fmt.Sprintf("--id=%d", first))
	check(lost, 1, 1, false, 0, 1, 0)
	run("queue:flush", "--older=1h", "--yes")
	check(lost, 0, 2, true, 0, 1, 1)

	l = trace{}
	counted := h.batch(step{Name: "bad", Fail: true}, step{Name: "bad", Fail: true})
	check(counted, 0, 2, true, 0, 1, 1)
	h.must(func(ctx context.Context) error {
		var row struct{ ID int64 }
		err := db.SelectOne(ctx, &row, "SELECT max(id) AS id FROM river_job WHERE state = 'cancelled'")
		first = row.ID
		return err
	})
	run("queue:forget", fmt.Sprintf("--id=%d", first))
	h.exec("UPDATE river_job SET finalized_at = " + on.ago("2 hours") + " WHERE state = 'cancelled'")
	run("queue:flush", "--older=1h", "--yes")
	check(counted, 0, 2, true, 0, 1, 1)
}

func TestPruneBatches(t *testing.T) { onEach(t, testPruneBatches) }

func testPruneBatches(t *testing.T, on target) {
	h := start(t, on, true, steps(&trace{}, nil))
	old, recent := h.batch(step{Name: "job"}), h.batch(step{Name: "job"})
	if _, err := h.cli("queue:work", "--stop-when-empty"); err != nil {
		t.Fatal(err)
	}
	unfinished := h.batch(step{Name: "job"})
	h.exec("UPDATE queue_batches SET created_at = " + on.ago("3 hours") + "")
	h.exec("UPDATE queue_batches SET finished_at = "+on.ago("2 hours")+" WHERE id = $1", old)
	h.must(func(ctx context.Context) error {
		if _, err := queue.PruneBatches(ctx, -time.Second); err == nil {
			t.Error("a negative duration was accepted")
		}
		n, err := queue.PruneBatches(ctx, time.Hour)
		if n != 1 {
			t.Errorf("pruned %d", n)
		}
		return err
	})
	if _, err := h.find(old); !errors.Is(err, queue.ErrNoBatch) {
		t.Errorf("old batch: %v", err)
	}
	for _, id := range []string{recent, unfinished} {
		if _, err := h.find(id); err != nil {
			t.Error(err)
		}
	}
}

func TestUnknownJobsWait(t *testing.T) { onEach(t, testUnknownJobsWait) }

func testUnknownJobsWait(t *testing.T, on target) {
	var l trace
	h := start(t, on, true, steps(&l, nil))
	h.must(func(ctx context.Context) error { return stepJob.Dispatch(ctx, step{Name: "a"}) })
	// As a newer release dispatched them.
	h.exec("INSERT INTO river_job (kind, args, max_attempts) VALUES ('newer', '{}', 5)")
	// Waits neither for that job, nor for a queue without workers or a paused one.
	h.exec("INSERT INTO river_job (kind, args, max_attempts, queue) VALUES ('step', '{}', 5, 'idle'), ('step', '{}', 5, 'paused')")
	h.exec("INSERT INTO river_queue (name, paused_at, updated_at) VALUES ('paused', " + on.ago("1 second") + ", " + on.ago("1 second") + ")")
	if _, err := h.cli("queue:work", "--stop-when-empty"); err != nil {
		t.Fatal(err)
	}
	h.must(func(ctx context.Context) error {
		n, err := db.Table("river_job").Where(db.Eq("kind", "newer"), db.Eq("state", "available"), db.Eq("attempt", 0)).Count(ctx)
		if err != nil || n != 1 || l.count("a") != 1 {
			t.Errorf("unknown jobs left alone: %d, %v, ran %q", n, err, l.all())
		}
		return nil
	})
}

// TestStaleAttempt: River rescued a job that still ran, and another attempt took over.
func TestStaleAttempt(t *testing.T) { onEach(t, testStaleAttempt) }

func testStaleAttempt(t *testing.T, on target) {
	for name, fail := range map[string]bool{"success": false, "failure": true} {
		t.Run(name, func(t *testing.T) {
			var l trace
			var broken atomic.Bool
			broken.Store(fail)
			release := make(chan struct{})
			started := make(chan struct{})
			var once sync.Once
			h := start(t, on, true, func(a *core.App) {
				steps(&l, &broken)(a)
				a.Queue("slow", queue.Attempts(1)).Command(func(context.Context, step) (core.NoOutput, core.NoErrors) {
					once.Do(func() { close(started) })
					<-release
					if fail {
						return core.NoOutput{}, queue.Discard(nil)
					}
					return core.NoOutput{}, nil
				})
				a.On(queue.Processed).Command(func(_ context.Context, r queue.Result) (core.NoOutput, core.NoErrors) {
					l.add(r.Attempt.Job + " " + string(r.Outcome))
					return core.NoOutput{}, nil
				})
			})
			var id string
			h.must(func(ctx context.Context) (err error) {
				id, err = queue.Batch{
					Jobs: []queue.Pending{queue.Chain(queue.Job[step]("slow").With(step{}), stepJob.With(step{Name: "next"}))},
					Then: []queue.Pending{stepJob.With(step{Name: "then"})},
				}.Dispatch(ctx)
				return err
			})
			h.serve()
			<-started
			// The newer attempt, which this worker does not run.
			h.exec("UPDATE river_job SET attempt = attempt + 1, max_attempts = 5 WHERE kind = 'slow'")
			close(release)
			eventually(t, "the stale attempt", func() bool {
				if l.count("slow snoozed") != 1 {
					return false
				}
				var n int64
				h.must(func(ctx context.Context) (err error) {
					n, err = db.Table("river_job").Where(db.Eq("kind", "slow"), db.In("state", "scheduled", "available")).Count(ctx)
					return err
				})
				return n == 1
			})
			if b, err := h.find(id); err != nil || b.Pending != 1 || b.Failed != 0 || l.count("next") != 0 {
				t.Errorf("batch = %+v, %v, ran %q", b, err, l.all())
			}
		})
	}
}

func TestPruneKeepsRetriedBatches(t *testing.T) { onEach(t, testPruneKeepsRetriedBatches) }

func testPruneKeepsRetriedBatches(t *testing.T, on target) {
	var l trace
	var broken atomic.Bool
	broken.Store(true)
	h := start(t, on, true, steps(&l, &broken))
	id := h.batch(step{Name: "job", Fail: true})
	stop := h.serve()
	eventually(t, "the failed batch", func() bool { b, err := h.find(id); return err == nil && !b.FinishedAt.IsZero() })
	stop()
	if _, err := h.cli("queue:retry", "--all"); err != nil {
		t.Fatal(err)
	}
	prune := func(want int64) {
		t.Helper()
		h.must(func(ctx context.Context) error {
			if n, err := queue.PruneBatches(ctx, 0); err != nil || n != want {
				t.Errorf("PruneBatches = %d, %v, want %d", n, err, want)
			}
			return nil
		})
	}
	prune(0)
	broken.Store(false)
	h.serve()
	eventually(t, "the retried job and Then", func() bool { return l.count("then") == 1 })
	prune(1)
	if l.count("finally") != 1 {
		t.Errorf("ran %q", l.all())
	}
}

// TestBatchCountIsRetried: a job given up while its batch can't count it runs again.
func TestBatchCountIsRetried(t *testing.T) { onEach(t, testBatchCountIsRetried) }

func testBatchCountIsRetried(t *testing.T, on target) {
	var l trace
	h := start(t, on, true, func(a *core.App) {
		steps(&l, nil)(a)
		a.On(queue.Processed).Command(func(_ context.Context, r queue.Result) (core.NoOutput, core.NoErrors) {
			if r.Outcome == queue.Snoozed {
				l.add("snoozed")
			}
			return core.NoOutput{}, nil
		})
	})
	id := h.batch(step{Name: "job", Fail: true})
	// Fails the updates of the batch until the trigger is dropped.
	if on.driver.Dialect == db.SQLite {
		h.exec("CREATE TRIGGER fail_now BEFORE UPDATE ON queue_batches BEGIN SELECT RAISE(ABORT, 'transient'); END")
	} else {
		h.exec("CREATE FUNCTION fail_now() RETURNS trigger LANGUAGE plpgsql AS 'BEGIN RAISE ''transient''; END'")
		h.exec("CREATE TRIGGER fail_now BEFORE UPDATE ON queue_batches FOR EACH ROW EXECUTE FUNCTION fail_now()")
	}
	h.serve()
	eventually(t, "the job that is not counted", func() bool { return l.count("snoozed") == 1 })
	if on.driver.Dialect == db.SQLite {
		h.exec("DROP TRIGGER fail_now")
	} else {
		h.exec("DROP TRIGGER fail_now ON queue_batches")
	}
	eventually(t, "the failed batch", func() bool { b, err := h.find(id); return err == nil && b.Failed == 1 && b.Pending == 0 })
	eventually(t, "the callbacks", func() bool { return l.count("catch") == 1 && l.count("finally") == 1 })
	if l.count("job failed") != 2 {
		t.Errorf("ran %q", l.all())
	}
}

// refusal is an error that says whether a retry can help.
type refusal bool

func (refusal) Error() string     { return "refused" }
func (r refusal) Permanent() bool { return bool(r) }

// slowDown is an error that says when a retry can help.
type slowDown time.Duration

func (slowDown) Error() string               { return "slow down" }
func (s slowDown) RetryAfter() time.Duration { return time.Duration(s) }

func TestRetryAfterErrors(t *testing.T) {
	down := errors.New("down")
	for name, tt := range map[string]struct {
		err  error
		want queue.Outcome
		wait time.Duration
	}{
		"wait":              {fmt.Errorf("wrapped: %w", slowDown(time.Hour)), queue.Snoozed, time.Hour},
		"no wait":           {slowDown(0), queue.Failed, 0},
		"negative":          {slowDown(-time.Hour), queue.Failed, 0},
		"the shortest wait": {errors.Join(slowDown(time.Hour), slowDown(time.Minute)), queue.Snoozed, time.Minute},
		"one is permanent":  {errors.Join(refusal(true), slowDown(time.Hour)), queue.Snoozed, time.Hour},
		"one may work now":  {errors.Join(slowDown(time.Hour), down), queue.Failed, 0},
		"all permanent":     {errors.Join(refusal(true), refusal(true)), queue.Failed, 0},
	} {
		t.Run(name, func(t *testing.T) {
			o, jobs := queuetest.Isolate(options(nil, func(a *core.App) {
				a.Queue("limited", queue.Attempts(1)).Command(func(context.Context, core.NoInput) (core.NoOutput, core.NoErrors) {
					return core.NoOutput{}, tt.err
				})
			}))
			if _, err := origo.New(o); err != nil {
				t.Fatal(err)
			}
			if r := queuetest.Attempt(t, jobs, queue.Job[core.NoInput]("limited"), core.NoInput{}); r.Outcome != tt.want || r.Wait != tt.wait || !errors.Is(r.Err, tt.err) {
				t.Errorf("Attempt = %+v, want %s after %s", r, tt.want, tt.wait)
			}
		})
	}
}

func TestPermanentErrors(t *testing.T) {
	down := errors.New("down")
	for name, tt := range map[string]struct {
		err  error
		want queue.Outcome
	}{
		"permanent":         {fmt.Errorf("wrapped: %w", refusal(true)), queue.Failed},
		"not permanent":     {refusal(false), queue.Retrying},
		"plain":             {down, queue.Retrying},
		"all permanent":     {errors.Join(refusal(true), refusal(true)), queue.Failed},
		"one may be solved": {errors.Join(refusal(true), down), queue.Retrying},
	} {
		t.Run(name, func(t *testing.T) {
			o, jobs := queuetest.Isolate(options(nil, func(a *core.App) {
				a.Queue("refused").Command(func(context.Context, core.NoInput) (core.NoOutput, core.NoErrors) {
					return core.NoOutput{}, tt.err
				})
			}))
			if _, err := origo.New(o); err != nil {
				t.Fatal(err)
			}
			if r := queuetest.Attempt(t, jobs, queue.Job[core.NoInput]("refused"), core.NoInput{}); r.Outcome != tt.want || !errors.Is(r.Err, tt.err) {
				t.Errorf("Attempt = %+v, want %s", r, tt.want)
			}
		})
	}
}
