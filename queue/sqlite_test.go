package queue_test

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/core"
	db "github.com/go-origo/origo/database"
	"github.com/go-origo/origo/database/migrate"
	"github.com/go-origo/origo/database/sqlite"
	"github.com/go-origo/origo/queue"
)

// TestSQLiteConcurrentDispatches: requests dispatch, in transactions and outside, while
// the workers run, without "database is locked".
func TestSQLiteConcurrentDispatches(t *testing.T) {
	const callers, each = 20, 10
	var ran, busy atomic.Int64
	on := onSQLite(t)
	// SQLite does not serve waiting writers in order: on a slow machine one of 20 can wait
	// longer than the default 5 seconds.
	on.url += "?busy_timeout=60000"
	h := start(t, on, true, func(a *core.App) {
		a.Queue("emails.welcome").Command(func(ctx context.Context, in welcome) (core.NoOutput, core.NoErrors) {
			ran.Add(1)
			return core.NoOutput{}, nil
		})
		a.On(queue.Processed).Command(func(_ context.Context, r queue.Result) (core.NoOutput, core.NoErrors) {
			if r.Outcome != queue.Succeeded {
				busy.Add(1)
			}
			return core.NoOutput{}, nil
		})
	})
	h.serve()
	h.must(func(ctx context.Context) error {
		errs := make([]error, callers)
		var wg sync.WaitGroup
		for i := range callers {
			wg.Go(func() {
				for n := range each {
					in := welcome{UserID: i*each + n + 1}
					var err error
					if n%2 == 0 {
						err = welcomeJob.Dispatch(ctx, in)
					} else {
						err = db.Transaction(ctx, func(ctx context.Context) error { return welcomeJob.Dispatch(ctx, in) })
					}
					errs[i] = errors.Join(errs[i], err)
				}
			})
		}
		wg.Wait()
		return errors.Join(errs...)
	})
	eventually(t, "every job", func() bool { return ran.Load() == callers*each })
	if busy.Load() != 0 {
		t.Errorf("%d attempts failed", busy.Load())
	}
}

// crashApp is an app of its own in each process, on the database file at path. Its job
// hangs in the process where hang is set.
func crashApp(t *testing.T, path string, hang func(), ran *atomic.Int64) (*core.App, func(func(context.Context) error)) {
	t.Helper()
	var f func(context.Context) error
	var run *core.Command[core.NoInput, core.NoOutput]
	o := options(map[string]string{"DATABASE_URL": "sqlite://" + path, "QUEUE_POLL_INTERVAL": "100ms"}, func(a *core.App) {
		a.Queue("emails.welcome").Command(func(ctx context.Context, _ welcome) (core.NoOutput, core.NoErrors) {
			if hang != nil {
				hang()
			}
			at, _ := queue.AttemptOf(ctx)
			ran.Store(int64(at.Number))
			return core.NoOutput{}, nil
		})
		run = a.Command(func(ctx context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
			return core.NoOutput{}, f(ctx)
		})
	})
	o.Configure = func(cfg *origo.Config, _ *origo.Env) {
		origo.Section[db.Config](cfg).Drivers = []db.Driver{sqlite.Driver}
	}
	app, err := origo.New(o)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = app.Close(context.Background()) })
	return app, func(fn func(context.Context) error) {
		t.Helper()
		f = fn
		if _, err := run.Call(t.Context(), core.NoInput{}); err != nil {
			t.Fatal(err)
		}
	}
}

// TestSQLiteCrash: a worker in another process, on the same file, dies during a job,
// which runs again once River takes it for abandoned.
func TestSQLiteCrash(t *testing.T) {
	var ran atomic.Int64
	if path := os.Getenv("ORIGO_TEST_CRASH_DB"); path != "" {
		app, _ := crashApp(t, path, func() { fmt.Println("running"); select {} }, &ran)
		t.Fatal(app.Exec(t.Context()))
	}
	path := t.TempDir() + "/app.db"
	app, call := crashApp(t, path, nil, &ran)
	call(func(ctx context.Context) error {
		_, err := migrate.Up(ctx, migrate.Options{Migrations: []migrate.Migration{
			{Name: "2026_01_01_000000_create_queue", Run: queue.Migrate, NoTransaction: true},
		}})
		return errors.Join(err, welcomeJob.Dispatch(ctx, welcome{UserID: 1}))
	})

	worker := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestSQLiteCrash$", "-test.v")
	worker.Env = append(os.Environ(), "ORIGO_TEST_CRASH_DB="+path)
	out, err := worker.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := worker.Start(); err != nil {
		t.Fatal(err)
	}
	for lines := bufio.NewScanner(out); lines.Scan() && !strings.Contains(lines.Text(), "running"); {
	}
	if err := worker.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = worker.Wait()

	call(func(ctx context.Context) error {
		sizes, err := queue.Sizes(ctx)
		if err != nil || len(sizes) != 1 || sizes[0].Running != 1 {
			t.Errorf("after the crash: %+v, %v", sizes, err)
		}
		// The job's timeout and an hour, and the worker's turn as leader, are over.
		_, err = db.Exec(ctx, "UPDATE river_job SET attempted_at = datetime('now', 'subsec', '-2 hours')")
		_, lerr := db.Exec(ctx, "DELETE FROM river_leader")
		return errors.Join(err, lerr)
	})
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- app.Exec(ctx) }()
	eventually(t, "the abandoned job", func() bool { return ran.Load() == 2 })
	cancel()
	if err := <-done; err != nil {
		t.Error(err)
	}
}
