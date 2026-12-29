package queue_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/cli"
	"github.com/go-origo/origo/core"
	db "github.com/go-origo/origo/database"
	"github.com/go-origo/origo/database/dbtest"
	"github.com/go-origo/origo/database/migrate"
	"github.com/go-origo/origo/database/postgres"
	"github.com/go-origo/origo/database/sqlite"
	"github.com/go-origo/origo/queue"
	"github.com/go-origo/origo/queue/queuetest"
)

// target is a database the suite runs on.
type target struct {
	url    string
	driver db.Driver
	queue  string // QUEUE_DRIVER
	store  queue.Store
}

// onEach runs a test on a SQLite file, and on PostgreSQL with ORIGO_TEST_POSTGRES_DSN. These
// tests mostly wait, so they run in parallel, after those that replace the default logger.
func onEach(t *testing.T, test func(t *testing.T, on target)) {
	t.Parallel()
	t.Run("sqlite", func(t *testing.T) {
		t.Parallel()
		test(t, onSQLite(t))
	})
	t.Run("postgres", func(t *testing.T) {
		dsn := os.Getenv("ORIGO_TEST_POSTGRES_DSN")
		if dsn == "" {
			t.Skip("ORIGO_TEST_POSTGRES_DSN is not set")
		}
		t.Parallel()
		test(t, target{dsn, postgres.Driver, "", nil})
	})
}

func onSQLite(t *testing.T) target {
	return target{"sqlite://" + t.TempDir() + "/app.db", sqlite.Driver, "", nil}
}

// ago is the time of the database before now, such as "2 hours".
func (on target) ago(d string) string {
	if on.driver.Dialect == db.SQLite {
		return "datetime('now', 'subsec', '-" + d + "')"
	}
	return "now() - interval '" + d + "'"
}

// harness is an app on a disposable database.
type harness struct {
	t   *testing.T
	app *core.App
	run *core.Command[core.NoInput, core.NoOutput]
	f   func(context.Context) error
	out bytes.Buffer

	mu       sync.Mutex
	reported []jobReport
}

// jobReport is an error the app reported, with the attempt it belongs to.
type jobReport struct {
	err error
	at  queue.Attempt
}

func (h *harness) reports() []jobReport {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.reported)
}

func start(t *testing.T, on target, tables bool, routes func(*core.App), env ...string) *harness {
	t.Helper()
	h := &harness{t: t}
	vars := map[string]string{
		"DATABASE_URL": on.url, "QUEUE_DRIVER": on.queue, "QUEUE_POLL_INTERVAL": "100ms", "QUEUE_SHUTDOWN_TIMEOUT": "10s", "QUEUE_QUEUES": "default=4,idle=0",
		"DATABASE_CONNECTIONS": "other", "DATABASE_OTHER_URL": on.url,
	}
	for _, v := range env {
		name, value, _ := strings.Cut(v, "=")
		vars[name] = value
	}
	o := options(vars, func(a *core.App) {
		routes(a)
		queue.Register(a)
		h.run = a.Command(func(ctx context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
			return core.NoOutput{}, h.f(ctx)
		})
	})
	o.Channels = append(o.Channels, cli.New(cli.Config{Out: &h.out}))
	o.Configure = func(cfg *origo.Config, _ *origo.Env) {
		origo.Section[db.Config](cfg).Drivers = []db.Driver{on.driver}
		origo.Section[queue.Config](cfg).Store = on.store
		cfg.Errors.Report = func(ctx context.Context, err error) {
			at, _ := queue.AttemptOf(ctx)
			h.mu.Lock()
			defer h.mu.Unlock()
			h.reported = append(h.reported, jobReport{err, at})
		}
	}
	o, _ = dbtest.Isolate(t, o)
	app, err := origo.New(o)
	if err != nil {
		t.Fatal(err)
	}
	h.app = app
	t.Cleanup(func() { _ = app.Close(context.Background()) })
	if tables {
		// Twice, as an update to a version that is already there.
		h.must(func(ctx context.Context) error {
			_, err := migrate.Up(ctx, migrate.Options{Migrations: []migrate.Migration{
				{Name: "2026_01_01_000000_create_queue", Run: queue.Migrate, NoTransaction: true},
				{Name: "2026_01_02_000000_update_queue", Run: queue.Migrate, NoTransaction: true},
			}})
			return err
		})
	}
	return h
}

func (h *harness) do(f func(context.Context) error) error {
	h.t.Helper()
	h.f = f
	_, err := h.run.Call(h.t.Context(), core.NoInput{})
	return err
}

func (h *harness) must(f func(context.Context) error) {
	h.t.Helper()
	if err := h.do(f); err != nil {
		h.t.Fatal(err)
	}
}

// serve works the queues until the returned function stops them.
func (h *harness) serve(args ...string) (stop func()) {
	h.t.Helper()
	ctx, cancel := context.WithCancel(h.t.Context())
	done := make(chan error, 1)
	go func() { done <- h.app.Exec(ctx, args...) }()
	stopped := false
	stop = func() {
		if stopped {
			return
		}
		stopped = true
		cancel()
		select {
		case err := <-done:
			if err != nil {
				h.t.Errorf("Exec = %v", err)
			}
		case <-time.After(20 * time.Second):
			h.t.Error("the workers did not stop")
		}
	}
	h.t.Cleanup(stop)
	return stop
}

func (h *harness) cli(args ...string) (string, error) {
	h.out.Reset()
	err := h.app.Exec(h.t.Context(), args...)
	return h.out.String(), err
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(15 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatalf("timeout: %s", what)
}

func TestDispatchJoinsTheTransaction(t *testing.T) { onEvery(t, testDispatchJoinsTheTransaction) }

func testDispatchJoinsTheTransaction(t *testing.T, on target) {
	var sum atomic.Int64
	var channel, wait atomic.Value
	h := start(t, on, true, func(a *core.App) {
		a.QUEUE("emails").Branch().QUEUE("welcome").Command(func(ctx context.Context, in welcome) (core.NoOutput, core.NoErrors) {
			channel.Store(core.Current(ctx).Channel)
			wait.Store(in.Wait)
			sum.Add(int64(in.UserID))
			return core.NoOutput{}, nil
		})
	})
	for _, args := range [][]string{nil, {"queue:work"}} {
		sum.Store(0)
		boom := errors.New("boom")
		if err := h.do(func(ctx context.Context) error {
			return db.Transaction(ctx, func(ctx context.Context) error {
				if err := welcomeJob.Dispatch(ctx, welcome{UserID: 1000}); err != nil {
					return err
				}
				return boom
			})
		}); !errors.Is(err, boom) {
			t.Fatalf("rollback = %v", err)
		}
		stop := h.serve(args...)
		h.must(func(ctx context.Context) error {
			err := db.Transaction(ctx, func(ctx context.Context) error {
				if err := welcomeJob.Dispatch(ctx, welcome{UserID: 1, Wait: time.Second}); err != nil {
					return err
				}
				time.Sleep(300 * time.Millisecond)
				if sum.Load() != 0 {
					t.Error("the job ran before the commit")
				}
				return nil
			})
			return errors.Join(err, welcomeJob.Dispatch(ctx, welcome{UserID: 10, Wait: time.Second}))
		})
		eventually(t, "both jobs", func() bool { return sum.Load() == 11 })
		stop()
	}
	if channel.Load() != "queue" || wait.Load() != time.Second {
		t.Errorf("channel = %v, wait = %v", channel.Load(), wait.Load())
	}
}

func TestFailures(t *testing.T) { onEvery(t, testFailures) }

func testFailures(t *testing.T, on target) {
	var runs atomic.Int64
	h := start(t, on, true, func(a *core.App) {
		a.QUEUE("emails.welcome", queue.Attempts(1)).Command(func(_ context.Context, in welcome) (core.NoOutput, core.NoErrors) {
			if runs.Add(1); runs.Load() == 1 {
				return core.NoOutput{}, errors.New("smtp is down")
			}
			return core.NoOutput{}, nil
		})
		a.QUEUE("bad.input").Command(func(_ context.Context, in strict) (core.NoOutput, core.NoErrors) { return core.NoOutput{}, nil })
	})
	h.serve()
	h.must(func(ctx context.Context) error {
		return errors.Join(welcomeJob.Dispatch(ctx, welcome{UserID: 1}), queue.Job[strict]("bad.input").Dispatch(ctx, strict{}))
	})
	var out string
	eventually(t, "two failed jobs", func() bool {
		var err error
		if out, err = h.cli("queue:failed"); err != nil {
			t.Fatal(err)
		}
		return strings.Count(out, `"id"`) == 2
	})
	// The cause is there for the operator, and an invalid input was not retried.
	if !strings.Contains(out, "smtp is down") || !strings.Contains(out, "never valid") || strings.Contains(out, `"attempts": 2`) {
		t.Errorf("queue:failed = %s", out)
	}
	if _, err := h.cli("queue:retry", "--id=1"); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the retry", func() bool { return runs.Load() == 2 })
	eventually(t, "the completion", func() bool { _, err := h.cli("queue:retry", "--id=1"); return err != nil })
	if _, err := h.cli("queue:retry", "--id=999"); err == nil || !strings.Contains(err.Error(), "no failed job") {
		t.Errorf("unknown ID = %v", err)
	}
	if runs.Load() != 2 {
		t.Errorf("a completed job ran again: %d runs", runs.Load())
	}
}

// strict has an input hook, which only the worker runs.
type strict struct{}

func (strict) Validate(context.Context) error {
	return core.FieldError{Field: "x", Message: "never valid"}
}

func TestRetryAndUniqueAndDelay(t *testing.T) { onEvery(t, testRetryAndUniqueAndDelay) }

func testRetryAndUniqueAndDelay(t *testing.T, on target) {
	var runs, once atomic.Int64
	h := start(t, on, true, func(a *core.App) {
		a.QUEUE("flaky").Command(func(context.Context, core.NoInput) (core.NoOutput, core.NoErrors) {
			if runs.Add(1) < 2 {
				panic("first attempt")
			}
			return core.NoOutput{}, nil
		})
		a.QUEUE("emails.welcome").Command(func(_ context.Context, in welcome) (core.NoOutput, core.NoErrors) {
			once.Add(int64(in.UserID))
			return core.NoOutput{}, nil
		})
	})
	h.must(func(ctx context.Context) error {
		return errors.Join(
			queue.Job[core.NoInput]("flaky").Dispatch(ctx, core.NoInput{}),
			welcomeJob.Dispatch(ctx, welcome{UserID: 1}, queue.Unique()),
			welcomeJob.Dispatch(ctx, welcome{UserID: 1}, queue.Unique()),
			welcomeJob.Dispatch(ctx, welcome{UserID: 10}, queue.Unique()),
			welcomeJob.Dispatch(ctx, welcome{UserID: 100}, queue.Delay(time.Hour)),
		)
	})
	h.serve()
	eventually(t, "the unique jobs", func() bool { return once.Load() == 11 })
	eventually(t, "the second attempt", func() bool { return runs.Load() == 2 })
	// Completed, so the same input may be queued again.
	h.must(func(ctx context.Context) error {
		time.Sleep(500 * time.Millisecond) // River records completions in batches
		return welcomeJob.Dispatch(ctx, welcome{UserID: 1}, queue.Unique())
	})
	eventually(t, "the repeated job", func() bool { return once.Load() == 12 })
}

func TestShutdownWaitsForRunningJobs(t *testing.T) { onEvery(t, testShutdownWaitsForRunningJobs) }

func testShutdownWaitsForRunningJobs(t *testing.T, on target) {
	started := make(chan struct{})
	var result atomic.Value
	h := start(t, on, true, func(a *core.App) {
		a.QUEUE("slow").Command(func(ctx context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
			close(started)
			select {
			case <-ctx.Done():
				result.Store("canceled")
			case <-time.After(time.Second):
				result.Store("finished")
			}
			return core.NoOutput{}, nil
		})
	})
	stop := h.serve()
	h.must(func(ctx context.Context) error {
		return queue.Job[core.NoInput]("slow").Dispatch(ctx, core.NoInput{})
	})
	<-started
	stop()
	if result.Load() != "finished" {
		t.Errorf("the running job was %v", result.Load())
	}
}

func TestMissingTables(t *testing.T) { onEach(t, testMissingTables) }

func testMissingTables(t *testing.T, on target) {
	h := start(t, on, false, func(a *core.App) { a.QUEUE("emails.welcome").Command(nop) })
	if err := h.do(func(ctx context.Context) error { return db.Transaction(ctx, queue.Migrate) }); err == nil || !strings.Contains(err.Error(), "NoTransaction") {
		t.Errorf("Migrate in a transaction = %v", err)
	}
	err := h.do(func(ctx context.Context) error { return welcomeJob.Dispatch(ctx, welcome{UserID: 1}) })
	if err == nil || !strings.Contains(err.Error(), "queue.Migrate") {
		t.Errorf("Dispatch = %v", err)
	}
	if err := h.app.Exec(t.Context()); err == nil || !strings.Contains(err.Error(), "queue.Migrate") {
		t.Errorf("Exec = %v", err)
	}
}

// owned has a field a resolver fills on the worker.
type owned struct {
	ID    int    `json:"id"`
	Owner string `ext:"owner"`
}

func TestResolvedFieldsStayOnTheWorker(t *testing.T) { onEvery(t, testResolvedFieldsStayOnTheWorker) }

func testResolvedFieldsStayOnTheWorker(t *testing.T, on target) {
	var got atomic.Value
	h := start(t, on, true, func(a *core.App) {
		a.Resolver("owner", func(context.Context, core.NoInput) (string, core.NoErrors) { return "ada", nil })
		a.QUEUE("owned").Command(func(_ context.Context, in owned) (core.NoOutput, core.NoErrors) {
			got.Store(in)
			return core.NoOutput{}, nil
		})
	})
	job := queue.Job[owned]("owned")
	if err := h.do(func(ctx context.Context) error { return job.Dispatch(ctx, owned{ID: 1, Owner: "eve"}) }); err == nil || !strings.Contains(err.Error(), "does not read the input field") {
		t.Errorf("a resolved field that is set = %v", err)
	}
	h.must(func(ctx context.Context) error { return job.Dispatch(ctx, owned{ID: 1}) })
	h.serve()
	eventually(t, "the job", func() bool { return got.Load() == owned{ID: 1, Owner: "ada"} })
}

type nested struct {
	Note core.Sometimes[string] `json:"note"`
	Kept core.Sometimes[string] `json:"kept"`
	Text int64                  `json:"text,string"`
}

// everything has the fields plain JSON would change on the way to the worker.
type everything struct {
	Ints    []int64                `json:"ints"`
	Max     uint64                 `json:"max"`
	Text    int64                  `json:"text,string"`
	Absent  core.Sometimes[string] `json:"absent"`
	Empty   core.Sometimes[string] `json:"empty"`
	Nested  nested                 `json:"nested"`
	When    time.Time              `json:"when"`
	Wait    time.Duration          `json:"wait"`
	Map     map[string]int         `json:"map"`
	Pointer *int                   `json:"pointer"`
	Zero    *int                   `json:"zero"`
	Hook    func()                 `ext:"hook"`
}

func TestInputRoundTrip(t *testing.T) { onEvery(t, testInputRoundTrip) }

func testInputRoundTrip(t *testing.T, on target) {
	var got atomic.Value
	var hooked atomic.Bool
	h := start(t, on, true, func(a *core.App) {
		a.Resolver("hook", func(context.Context, core.NoInput) (func(), core.NoErrors) {
			return func() { hooked.Store(true) }, nil
		})
		a.QUEUE("all").Command(func(_ context.Context, in everything) (core.NoOutput, core.NoErrors) {
			in.Hook()
			in.Hook = nil
			got.Store(in)
			return core.NoOutput{}, nil
		})
	})
	want := everything{
		Ints: []int64{1<<53 + 1, math.MaxInt64, math.MinInt64}, Max: math.MaxUint64, Text: 1<<60 + 1,
		Empty:  core.Some(""),
		Nested: nested{Kept: core.Some(""), Text: 1<<60 + 1},
		When:   time.Date(2026, 1, 2, 3, 4, 5, 6, time.UTC), Wait: time.Minute,
		Map: map[string]int{"a": 1, "<b>": 0}, Zero: new(int),
	}
	h.must(func(ctx context.Context) error { return queue.Job[everything]("all").Dispatch(ctx, want) })
	h.serve()
	eventually(t, "the job", func() bool { return got.Load() != nil })
	if !reflect.DeepEqual(got.Load(), want) || !hooked.Load() {
		t.Errorf("got  %+v\nwant %+v", got.Load(), want)
	}
}

func TestUniqueIgnoresMapOrder(t *testing.T) { onEvery(t, testUniqueIgnoresMapOrder) }

func testUniqueIgnoresMapOrder(t *testing.T, on target) {
	type input struct {
		M map[string]int `json:"m"`
	}
	h := start(t, on, true, func(a *core.App) {
		a.QUEUE("maps").Command(func(context.Context, input) (core.NoOutput, core.NoErrors) { return core.NoOutput{}, nil })
	})
	h.must(func(ctx context.Context) error {
		for range 20 {
			in := input{map[string]int{"a": 1, "b": 2, "c": 3, "d": 4, "e": 5}}
			if err := queue.Job[input]("maps").Dispatch(ctx, in, queue.Unique()); err != nil {
				return err
			}
		}
		if n := stored(ctx, t); n != 1 {
			t.Errorf("%d jobs, want 1", n)
		}
		return nil
	})
}

func TestDispatchInAnotherConnectionsTransaction(t *testing.T) {
	onEach(t, testDispatchInAnotherConnectionsTransaction)
	for _, driver := range []string{"sync", "discard"} {
		t.Run(driver, func(t *testing.T) {
			on := onSQLite(t)
			on.queue = driver
			testDispatchInAnotherConnectionsTransaction(t, on)
		})
	}
}

func testDispatchInAnotherConnectionsTransaction(t *testing.T, on target) {
	routes := func(a *core.App) { a.QUEUE("emails.welcome").Command(nop) }
	h := start(t, on, true, routes)
	dispatch := func(ctx context.Context) error { return welcomeJob.Dispatch(ctx, welcome{UserID: 1}) }
	h.must(func(ctx context.Context) error {
		if err := db.Transaction(db.Connection(ctx, "other"), dispatch); err == nil || !strings.Contains(err.Error(), "another connection") {
			t.Errorf("Dispatch = %v", err)
		}
		if err := db.Transaction(db.Connection(ctx, "other"), func(ctx context.Context) error {
			_, err := queue.Batch{Jobs: []queue.Pending{welcomeJob.With(welcome{UserID: 1})}}.Dispatch(ctx)
			return err
		}); err == nil || !strings.Contains(err.Error(), "another connection") {
			t.Errorf("Batch.Dispatch = %v", err)
		}
		return db.Transaction(db.Connection(ctx, "other"), func(ctx context.Context) error { return dispatch(db.Outside(ctx)) })
	})

	o := options(map[string]string{"DATABASE_URL": on.url, "DATABASE_CONNECTIONS": "other", "DATABASE_OTHER_URL": on.url}, routes)
	o.Configure = func(cfg *origo.Config, _ *origo.Env) {
		origo.Section[db.Config](cfg).Drivers = []db.Driver{on.driver}
	}
	o, jobs := queuetest.Isolate(o)
	if err := call(t, o, func(ctx context.Context) error {
		if err := db.Transaction(db.Connection(ctx, "other"), dispatch); err == nil || !strings.Contains(err.Error(), "another connection") {
			t.Errorf("Dispatch with queuetest = %v", err)
		}
		return db.Transaction(ctx, dispatch)
	}); err != nil {
		t.Fatal(err)
	}
	queuetest.AssertCount(t, jobs, 1)
}

func TestDispatchInAMigration(t *testing.T) { onEach(t, testDispatchInAMigration) }

func testDispatchInAMigration(t *testing.T, on target) {
	h := start(t, on, true, func(a *core.App) { a.QUEUE("emails.welcome").Command(nop) })
	dispatch := func(ctx context.Context) error { return welcomeJob.Dispatch(ctx, welcome{UserID: 1}) }
	h.must(func(ctx context.Context) error {
		_, err := migrate.Up(ctx, migrate.Options{Migrations: []migrate.Migration{
			{Name: "2026_01_01_000000_create_queue", Run: queue.Migrate, NoTransaction: true},
			{Name: "2026_01_02_000000_update_queue", Run: queue.Migrate, NoTransaction: true},
			{Name: "2026_01_03_000000_backfill", Run: dispatch, NoTransaction: true},
		}})
		return err
	})
	h.must(dispatch)
}

func TestDiscardAndSnooze(t *testing.T) { onEvery(t, testDiscardAndSnooze) }

func testDiscardAndSnooze(t *testing.T, on target) {
	var discarded, snoozed atomic.Int64
	h := start(t, on, true, func(a *core.App) {
		a.QUEUE("discard").Command(func(context.Context, core.NoInput) (core.NoOutput, core.NoErrors) {
			discarded.Add(1)
			return core.NoOutput{}, fmt.Errorf("wrapped: %w", queue.Discard(errors.New("account closed")))
		})
		a.QUEUE("snooze", queue.Attempts(1)).Command(func(ctx context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
			if snoozed.Add(1) < 3 {
				return core.NoOutput{}, db.Transaction(ctx, func(context.Context) error { return queue.Snooze(-time.Second) })
			}
			return core.NoOutput{}, nil
		})
	})
	h.must(func(ctx context.Context) error {
		return errors.Join(
			queue.Job[core.NoInput]("discard").Dispatch(ctx, core.NoInput{}),
			queue.Job[core.NoInput]("snooze").Dispatch(ctx, core.NoInput{}),
		)
	})
	h.serve()
	eventually(t, "the snoozed job", func() bool { return snoozed.Load() == 3 })
	var out string
	eventually(t, "the discarded job", func() bool {
		out, _ = h.cli("queue:failed")
		return strings.Contains(out, "account closed")
	})
	if strings.Count(out, `"id"`) != 1 || strings.Contains(out, "JobCancelError") || discarded.Load() != 1 {
		t.Errorf("queue:failed = %s after %d runs", out, discarded.Load())
	}
}
