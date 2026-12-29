package queue_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/cli"
	"github.com/go-origo/origo/core"
	db "github.com/go-origo/origo/database"
	"github.com/go-origo/origo/queue"
)

var errMail = errors.New("smtp is down")

// logged binds the steps with their OnFailure, and logs the outcome of each.
func logged(l *trace) func(*testApp) {
	return func(a *testApp) {
		a.QUEUE("step", queue.Attempts(5), queue.OnFailure(func(_ context.Context, in step, err error) error {
			l.add("gave up " + in.Name + ": " + err.Error())
			return nil
		})).Command(func(ctx context.Context, in step) (core.NoOutput, core.NoErrors) {
			if at, _ := queue.AttemptOf(ctx); core.Current(ctx).Channel != "queue" || at.ID == 0 || at.Number != 1 || at.Max != 1 {
				l.add("a wrong attempt")
			}
			l.add(in.Name)
			if in.Fail {
				return core.NoOutput{}, errMail
			}
			return core.NoOutput{}, nil
		})
		a.ON(queue.Processed).Command(func(_ context.Context, r queue.Result) (core.NoOutput, core.NoErrors) {
			l.add(string(r.Outcome))
			return core.NoOutput{}, nil
		})
	}
}

func (l *trace) want(t *testing.T, want ...string) {
	t.Helper()
	if got := l.all(); !slices.Equal(got, want) {
		t.Errorf("ran  %q\nwant %q", got, want)
	}
}

// TestSync has no database: the driver is sync by default.
func TestSync(t *testing.T) {
	var l trace
	if err := call(t, options(nil, logged(&l)), func(ctx context.Context) error {
		if err := stepJob.Dispatch(ctx, step{Name: "b", Fail: true}, queue.Debounce("b", time.Hour, 0)); !errors.Is(err, errMail) {
			t.Errorf("Dispatch of a failing job = %v", err)
		}
		return stepJob.Dispatch(ctx, step{Name: "a"}, queue.Delay(time.Hour), queue.Unique())
	}); err != nil {
		t.Fatal(err)
	}
	l.want(t, "b", "gave up b: smtp is down", "failed", "a", "succeeded")
}

func TestSyncReturnsEachError(t *testing.T) {
	var l trace
	if err := call(t, options(nil, logged(&l)), func(ctx context.Context) error {
		err := stepJob.DispatchMany(ctx, []step{{Name: "a", Fail: true}, {Name: "b"}, {Name: "c", Fail: true}})
		if !errors.Is(err, errMail) || strings.Count(err.Error(), `queue: job "step": smtp is down`) != 2 {
			t.Errorf("DispatchMany = %v", err)
		}
		if err := welcomeJob.Dispatch(ctx, welcome{}); err == nil {
			t.Error("Dispatch accepted an unknown job")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	l.want(t, "a", "gave up a: smtp is down", "failed", "b", "succeeded", "c", "gave up c: smtp is down", "failed")
}

func TestSyncRunsAsOnAWorker(t *testing.T) {
	type key struct{}
	var runs atomic.Int64
	job := func(name string) queue.Job[core.NoInput] { return queue.Job[core.NoInput](name) }
	o := options(nil, func(a *testApp) {
		a.QUEUE("checked").Command(func(context.Context, strict) (core.NoOutput, core.NoErrors) { return core.NoOutput{}, nil })
		a.QUEUE("alone").Command(func(ctx context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
			if ctx.Value(key{}) != nil {
				t.Error("the job sees the values of its caller, which a worker does not have")
			}
			return core.NoOutput{}, nil
		})
		a.QUEUE("slow", queue.Timeout(20*time.Millisecond)).Command(func(ctx context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
			<-ctx.Done()
			return core.NoOutput{}, ctx.Err()
		})
		a.QUEUE("endless", queue.Timeout(queue.NoTimeout)).Command(func(ctx context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
			<-ctx.Done()
			return core.NoOutput{}, ctx.Err()
		})
		a.QUEUE("panics").Command(func(context.Context, core.NoInput) (core.NoOutput, core.NoErrors) { panic("boom") })
		a.QUEUE("later").Command(func(context.Context, core.NoInput) (core.NoOutput, core.NoErrors) {
			return core.NoOutput{}, queue.Snooze(time.Minute)
		})
		a.QUEUE("limited").Command(func(context.Context, core.NoInput) (core.NoOutput, core.Err[tooMany]) {
			return core.NoOutput{}, tooMany{After: 60}
		})
		a.QUEUE("itself").Command(func(ctx context.Context, in core.NoInput) (core.NoOutput, core.NoErrors) {
			runs.Add(1)
			return core.NoOutput{}, job("itself").Dispatch(ctx, in, queue.Delay(time.Minute))
		})
	})
	if err := call(t, o, func(ctx context.Context) error {
		if err := job("alone").Dispatch(context.WithValue(ctx, key{}, "user"), core.NoInput{}); err != nil {
			t.Error(err)
		}
		if err := queue.Job[strict]("checked").Dispatch(ctx, strict{}); err == nil || !strings.Contains(err.Error(), "never valid") {
			t.Errorf("Validate = %v", err)
		}
		canceled, cancel := context.WithCancel(ctx)
		cancel()
		if err := job("endless").Dispatch(canceled, core.NoInput{}); !errors.Is(err, context.Canceled) {
			t.Errorf("a canceled caller = %v", err)
		}
		for name, want := range map[string]string{
			"slow": "deadline exceeded", "panics": "panic: boom", "later": "asked to run again in 1m0s",
			"limited": "asked to run again in 1m0s", "itself": "never ends",
		} {
			if err := job(name).Dispatch(ctx, core.NoInput{}); err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("%s = %v, want %q", name, err, want)
			} else if strings.Count(err.Error(), "queue: job") != 1 {
				t.Errorf("%s names more than the job that failed: %.200s", name, err)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if n := runs.Load(); n != 10_000 {
		t.Errorf("a job that dispatches itself ran %d times", n)
	}
}

func TestSyncChainsAndBatches(t *testing.T) {
	var l trace
	if err := call(t, options(nil, logged(&l)), func(ctx context.Context) error {
		s := func(name string, fail bool) queue.Pending { return stepJob.With(step{Name: name, Fail: fail}) }
		err := queue.Chain(s("one", false), s("two", true), s("never", false)).Dispatch(ctx)
		if !errors.Is(err, errMail) {
			t.Errorf("chain = %v", err)
		}
		l.want(t, "one", "succeeded", "two", "gave up two: smtp is down", "failed")

		batch := func(jobs ...queue.Pending) (queue.BatchStatus, error) {
			l.mu.Lock()
			l.log = nil
			l.mu.Unlock()
			id, err := queue.Batch{
				Name: "import", Jobs: jobs,
				Then: []queue.Pending{s("then", false)}, Catch: []queue.Pending{s("catch", false)}, Finally: []queue.Pending{s("finally", false)},
			}.Dispatch(ctx)
			b, ferr := queue.FindBatch(ctx, id)
			if ferr != nil || b.Name != "import" || b.CreatedAt.IsZero() || b.FinishedAt.IsZero() {
				t.Errorf("FindBatch = %+v, %v", b, ferr)
			}
			return b, err
		}
		b, err := batch(queue.Chain(s("one", false), s("two", false)), s("three", false))
		if err != nil || b.Total != 2 || b.Pending != 0 || b.Failed != 0 {
			t.Errorf("batch = %+v, %v", b, err)
		}
		l.want(t, "one", "succeeded", "two", "succeeded", "three", "succeeded", "then", "succeeded", "finally", "succeeded")

		b, err = batch(s("one", true), s("two", true), s("three", false))
		if !errors.Is(err, errMail) || b.Total != 3 || b.Pending != 0 || b.Failed != 2 {
			t.Errorf("failed batch = %+v, %v", b, err)
		}
		if l.count("three") != 1 || l.count("then") != 0 || l.count("catch") != 1 || l.count("finally") != 1 {
			t.Errorf("ran %q", l.all())
		}

		if n, err := queue.PruneBatches(ctx, time.Hour); n != 0 || err != nil {
			t.Errorf("PruneBatches = %d, %v", n, err)
		}
		if n, err := queue.PruneBatches(ctx, 0); n != 2 || err != nil {
			t.Errorf("PruneBatches = %d, %v", n, err)
		}
		if _, err := queue.FindBatch(ctx, b.ID); !errors.Is(err, queue.ErrNoBatch) {
			t.Errorf("a pruned batch = %v", err)
		}
		if err := queue.CancelBatch(ctx, b.ID); !errors.Is(err, queue.ErrNoBatch) {
			t.Errorf("CancelBatch = %v", err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// onSync is an app on SQLite with QUEUE_DRIVER=sync.
func onSync(t *testing.T, routes func(*testApp)) *harness {
	on := onSQLite(t)
	on.queue = "sync"
	return start(t, on, true, routes)
}

func TestSyncWaitsForTheCommit(t *testing.T) {
	var l trace
	h := onSync(t, logged(&l))
	boom := errors.New("boom")
	h.must(func(ctx context.Context) error {
		if err := db.Transaction(ctx, func(ctx context.Context) error {
			return errors.Join(stepJob.Dispatch(ctx, step{Name: "rolled back"}), boom)
		}); !errors.Is(err, boom) {
			t.Errorf("rollback = %v", err)
		}
		// The write is done, so what fails after it is not the error of the transaction.
		return db.Transaction(ctx, func(ctx context.Context) error {
			err := db.Transaction(ctx, func(ctx context.Context) error {
				return stepJob.DispatchMany(ctx, []step{{Name: "a", Fail: true}, {Name: "b"}})
			})
			l.add("commit")
			return err
		})
	})
	l.want(t, "commit", "a", "gave up a: smtp is down", "failed", "b", "succeeded")
	// The migration made the tables, for the day the driver is database.
	h.must(func(ctx context.Context) error {
		n, err := db.Table("river_job").Count(ctx)
		if n != 0 {
			t.Errorf("%d stored jobs", n)
		}
		return err
	})
}

// TestSyncCancelBatch: a job stops its batch, whose ID was saved in the transaction that
// dispatched it.
func TestSyncCancelBatch(t *testing.T) {
	var l trace
	var id atomic.Value
	h := onSync(t, func(a *testApp) {
		logged(&l)(a)
		a.QUEUE("stop").Command(func(ctx context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
			return core.NoOutput{}, queue.CancelBatch(ctx, id.Load().(string))
		})
	})
	h.must(func(ctx context.Context) error {
		return db.Transaction(ctx, func(ctx context.Context) error {
			made, err := queue.Batch{
				Jobs:    []queue.Pending{queue.Job[core.NoInput]("stop").With(core.NoInput{}), stepJob.With(step{Name: "skipped"})},
				Then:    []queue.Pending{stepJob.With(step{Name: "then"})},
				Finally: []queue.Pending{stepJob.With(step{Name: "finally"})},
			}.Dispatch(ctx)
			id.Store(made)
			return err
		})
	})
	l.want(t, "succeeded", "skipped", "finally", "succeeded")
	if b, err := h.find(id.Load().(string)); err != nil || b.CanceledAt.IsZero() || b.Pending != 0 {
		t.Errorf("batch = %+v, %v", b, err)
	}
}

func TestSyncConsole(t *testing.T) {
	h := onSync(t, logged(&trace{}))
	for want, args := range map[string][]string{
		"QUEUE_DRIVER=sync and discard keep no jobs": {"queue:work"},
		"no failed job":      {"queue:retry", "--id=1"},
		"no worker has ever": {"queue:pause", "--queue=default"},
	} {
		if _, err := h.cli(args...); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q = %v, want %q", args, err, want)
		}
	}
	for want, args := range map[string][]string{
		`"queues": []`: {"queue:stats"},
		`"jobs": []`:   {"queue:failed"},
		`"retried": 0`: {"queue:retry", "--all"},
		`"deleted": 0`: {"queue:flush", "--yes"},
	} {
		if out, err := h.cli(args...); err != nil || !strings.Contains(out, want) {
			t.Errorf("%q = %s, %v, want %q", args, out, err, want)
		}
	}
}

// TestSyncOutlastsTheCommit: db.AfterCommit allows its callbacks 30 seconds in all, but jobs
// have their own limit.
func TestSyncOutlastsTheCommit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var l trace
		h := onSync(t, func(a *testApp) {
			logged(&l)(a)
			a.QUEUE("slow").Command(func(ctx context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
				select {
				case <-time.After(40 * time.Second):
					return core.NoOutput{}, nil
				case <-ctx.Done():
					return core.NoOutput{}, ctx.Err()
				}
			})
		})
		slow := queue.Job[core.NoInput]("slow")
		h.must(func(ctx context.Context) error {
			return db.Transaction(ctx, func(ctx context.Context) error {
				_, err := queue.Batch{
					Jobs: []queue.Pending{queue.Chain(slow.With(core.NoInput{}), slow.With(core.NoInput{}))},
					Then: []queue.Pending{stepJob.With(step{Name: "then"})},
				}.Dispatch(ctx)
				return errors.Join(err, slow.Dispatch(ctx, core.NoInput{}))
			})
		})
		l.want(t, "succeeded", "succeeded", "then", "succeeded", "succeeded")
	})
}

// TestSyncListeners: a queued listener that fails does not stop the others.
func TestSyncListeners(t *testing.T) {
	var l trace
	listener := func(name string, err error) func(context.Context, paid) (core.NoOutput, core.NoErrors) {
		return func(context.Context, paid) (core.NoOutput, core.NoErrors) {
			l.add(name)
			return core.NoOutput{}, err
		}
	}
	if err := call(t, options(nil, func(a *testApp) {
		a.ON(orderPaid).Command(listener("plain", nil))
		a.QUEUE("l.one", queue.When(orderPaid)).Command(listener("one", errMail))
		a.QUEUE("l.two", queue.When(orderPaid)).Command(listener("two", nil))
	}), func(ctx context.Context) error {
		if err := orderPaid.Dispatch(ctx, paid{1}); !errors.Is(err, errMail) || err.Error() != `queue: job "l.one": smtp is down` {
			t.Errorf("Dispatch = %v", err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	l.want(t, "one", "two", "plain")
}

// TestWhen: any events, under a prefix and with another channel, as event:list shows it.
func TestWhen(t *testing.T) {
	shipped := core.KeyedEvent[paid]("orders.shipped")
	var l trace
	o := options(nil, func(a *testApp) {
		a.QUEUE("orders").Branch().QUEUE("notify", queue.When(orderPaid), queue.Attempts(2), queue.When(shipped)).CLI("notify").Command(func(ctx context.Context, in paid) (core.NoOutput, core.NoErrors) {
			l.add(fmt.Sprint(core.Current(ctx).Channel, " ", core.Current(ctx).Command.Address("queue"), " ", in.Order))
			return core.NoOutput{}, nil
		})
	})
	channels := func() { o.Channels = []core.Channel{queue.New(), cli.New(cli.Config{})} }
	channels()
	if err := call(t, o, func(ctx context.Context) error {
		return errors.Join(shipped.Dispatch(ctx, "7", paid{1}), orderPaid.Dispatch(ctx, paid{2}))
	}); err != nil {
		t.Fatal(err)
	}
	l.want(t, "queue orders.notify 1", "queue orders.notify 2")
	for _, args := range [][]string{{"orders.shipped", "event:list"}, {"orders.notify", "route:list", "--channel=queue"}, {"orders.shipped", "route:show", "orders.notify"}} {
		channels()
		var out bytes.Buffer
		if ok, code := origo.Builtin(o, args[1:], &out, &out); !ok || code != 0 || !strings.Contains(out.String(), args[0]) {
			t.Errorf("%q: exit %d: %s", args[1:], code, &out)
		}
	}
}

func TestDiscard(t *testing.T) {
	var l trace
	if err := call(t, options(map[string]string{"QUEUE_DRIVER": "discard"}, func(a *testApp) {
		logged(&l)(a)
		a.QUEUE("emails.welcome").Command(nop)
	}), func(ctx context.Context) error {
		if err := welcomeJob.Dispatch(ctx, welcome{}); err == nil {
			t.Error("an invalid input was accepted")
		}
		id, err := queue.Batch{Jobs: []queue.Pending{stepJob.With(step{Name: "batch"})}}.Dispatch(ctx)
		if id == "" {
			t.Error("a batch without an ID")
		}
		if _, err := queue.FindBatch(ctx, id); !errors.Is(err, queue.ErrNoBatch) {
			t.Errorf("FindBatch = %v", err)
		}
		if err := queue.CancelBatch(ctx, id); !errors.Is(err, queue.ErrNoBatch) {
			t.Errorf("CancelBatch = %v", err)
		}
		return errors.Join(err, stepJob.Dispatch(ctx, step{Name: "dropped"}))
	}); err != nil {
		t.Fatal(err)
	}
	l.want(t)
}

// TestStartWarning: only a driver nobody chose is worth a warning.
func TestStartWarning(t *testing.T) {
	old := slog.Default()
	t.Cleanup(func() { slog.SetDefault(old) })
	for driver, want := range map[string]int{"": 1, "sync": 0} {
		var out bytes.Buffer
		slog.SetDefault(slog.New(slog.NewTextHandler(&out, nil)))
		app, err := origo.New(options(map[string]string{"QUEUE_DRIVER": driver}, func(a *testApp) { a.QUEUE("emails.welcome").Command(nop) }))
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
		err = app.Exec(ctx)
		cancel()
		if n := strings.Count(out.String(), "no database is configured"); err != nil || n != want {
			t.Errorf("QUEUE_DRIVER=%q: %d warnings, %v\n%s", driver, n, err, &out)
		}
	}
}

func TestDeploy(t *testing.T) {
	for driver, want := range map[string]string{
		"": "QUEUE_DRIVER is not set", "sync": "QUEUE_DRIVER is sync", "discard": "QUEUE_DRIVER is discard", "database": "",
	} {
		var stdout, stderr strings.Builder
		origo.Builtin(options(map[string]string{"QUEUE_DRIVER": driver}, nil), []string{"deploy:check"}, &stdout, &stderr)
		out := stdout.String()
		if !strings.Contains(out, "deploy-env") || !strings.Contains(out, want) || strings.Contains(out, "deploy-module: queue") != (want != "") {
			t.Errorf("QUEUE_DRIVER=%q: want %q in\n%s%s", driver, want, out, &stderr)
		}
	}
}

func TestAbout(t *testing.T) {
	var stdout, stderr strings.Builder
	origo.Builtin(options(nil, nil), []string{"about"}, &stdout, &stderr)
	if !strings.Contains(stdout.String(), "queue (sync, without a database)") {
		t.Errorf("about:\n%s%s", &stdout, &stderr)
	}
}
