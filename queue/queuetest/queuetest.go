// Package queuetest records dispatched jobs in tests, without a database:
//
//	opts, jobs := queuetest.Isolate(bootstrap.Options())
//	c := origotest.New(t, opts)
//	c.HTTP("POST /users", origotest.JSON(in)).OK()
//	queuetest.AssertDispatched(t, jobs, emails.Welcome, func(in emails.WelcomeInput) bool { return in.UserID == 1 })
//
// Recorded jobs run only with Drain; Attempt runs one job as a worker does. Run checks a
// queue.Store.
package queuetest

import (
	"context"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/queue"
	"github.com/go-origo/origo/queue/internal/seam"
)

// Fake records the dispatched jobs of an app.
type Fake struct {
	hooks *seam.Fake
	mu    sync.Mutex
	jobs  []queue.Dispatched
}

// Named is a queue.Job of any input.
type Named interface{ Name() string }

// Isolate records the jobs of the app instead of storing them, after its own
// Configure. A job dispatched in a transaction is recorded once it commits. With only,
// it records those jobs and stores the others.
func Isolate[S any](o origo.Options[S], only ...Named) (origo.Options[S], *Fake) {
	f := &Fake{}
	f.hooks = &seam.Fake{Insert: f.record, Fakes: func(job string) bool {
		return len(only) == 0 || slices.ContainsFunc(only, func(n Named) bool { return n.Name() == job })
	}}
	configure := o.Configure
	o.Configure = func(cfg *origo.Config, env *origo.Env) {
		if configure != nil {
			configure(cfg, env)
		}
		seam.Set(origo.Section[queue.Config](cfg), f.hooks)
	}
	return o, f
}

func (f *Fake) record(_ context.Context, d any) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.jobs = append(f.jobs, d.(queue.Dispatched))
	return nil
}

// Result is how an attempt ended.
type Result struct {
	Job     string
	Outcome queue.Outcome
	// Wait is that of a snooze.
	Wait time.Duration
	Err  error
}

// Attempt runs a job once, as a worker does: encoded and decoded, through its middleware,
// resolvers and validation. It neither retries it nor calls OnFailure. number is that of
// queue.AttemptOf, 1 by default. Build the app of f first.
func Attempt[T any](t testing.TB, f *Fake, job queue.Job[T], in T, number ...int) Result {
	t.Helper()
	n := 1
	if len(number) > 0 {
		n = number[0]
	}
	return f.attempt(t, job.Name(), in, n)
}

func (f *Fake) attempt(t testing.TB, job string, in any, number int) Result {
	t.Helper()
	if f.hooks.Attempt == nil {
		t.Fatal("queuetest: build the app with the options of Isolate first")
	}
	outcome, wait, err := f.hooks.Attempt(t.Context(), job, in, number)
	return Result{job, outcome.(queue.Outcome), time.Duration(wait), err}
}

// Drain runs the recorded jobs once each, in order and whatever their delay, with those
// they dispatch and the next jobs of a chain that succeeds, and forgets them. It does not
// run the callbacks of a batch.
func (f *Fake) Drain(t testing.TB) []Result {
	t.Helper()
	var out []Result
	for {
		f.mu.Lock()
		if len(f.jobs) == 0 {
			f.mu.Unlock()
			return out
		}
		d := f.jobs[0]
		f.jobs = f.jobs[1:]
		f.mu.Unlock()
		if len(out) == 10_000 {
			t.Fatal("queuetest: Drain ran 10000 jobs: do they dispatch each other forever?")
		}
		r := f.attempt(t, d.Job, d.Input, 1)
		out = append(out, r)
		if r.Outcome == queue.Succeeded && len(d.Chain) > 0 {
			next := d.Chain[0]
			next.Chain = d.Chain[1:]
			_ = f.record(t.Context(), next)
		}
	}
}

// Jobs returns the recorded jobs, in order.
func (f *Fake) Jobs() []queue.Dispatched {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.jobs)
}

// Reset forgets the recorded jobs.
func (f *Fake) Reset() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.jobs = nil
}

func count[T any](f *Fake, job queue.Job[T], match []func(T) bool) int {
	n := 0
	for _, d := range f.Jobs() {
		in, ok := d.Input.(T)
		if ok && d.Job == string(job) && !slices.ContainsFunc(match, func(m func(T) bool) bool { return !m(in) }) {
			n++
		}
	}
	return n
}

// AssertDispatched fails unless job was dispatched with an input every match accepts.
func AssertDispatched[T any](t testing.TB, f *Fake, job queue.Job[T], match ...func(T) bool) {
	t.Helper()
	if count(f, job, match) == 0 {
		t.Fatalf("no matching job %q was dispatched", string(job))
	}
}

// AssertNotDispatched fails if job was dispatched with an input every match accepts.
func AssertNotDispatched[T any](t testing.TB, f *Fake, job queue.Job[T], match ...func(T) bool) {
	t.Helper()
	if n := count(f, job, match); n != 0 {
		t.Fatalf("job %q was dispatched %d times", string(job), n)
	}
}

// AssertCount fails unless want jobs were dispatched in all.
func AssertCount(t testing.TB, f *Fake, want int) {
	t.Helper()
	if got := len(f.Jobs()); got != want {
		t.Fatalf("%d jobs were dispatched, want %d", got, want)
	}
}
