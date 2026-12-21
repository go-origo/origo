// Package queuetest records dispatched jobs in tests, without a database:
//
//	opts, jobs := queuetest.Isolate(bootstrap.Options())
//	c := origotest.New(t, opts)
//	c.HTTP("POST /users", origotest.JSON(in)).OK()
//	queuetest.AssertDispatched(t, jobs, emails.Welcome, func(in emails.WelcomeInput) bool { return in.UserID == 1 })
//
// Recorded jobs never run: test a job by calling its command.
package queuetest

import (
	"context"
	"slices"
	"sync"
	"testing"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/queue"
	"github.com/go-origo/origo/queue/internal/seam"
)

// Fake records the dispatched jobs of an app.
type Fake struct {
	mu   sync.Mutex
	jobs []queue.Dispatched
}

// Isolate records the jobs of the app instead of storing them, after its own
// Configure. A job dispatched in a transaction is recorded once it commits.
func Isolate[S any](o origo.Options[S]) (origo.Options[S], *Fake) {
	f := &Fake{}
	configure := o.Configure
	o.Configure = func(cfg *origo.Config, env *origo.Env) {
		if configure != nil {
			configure(cfg, env)
		}
		seam.SetInsert(origo.Section[queue.Config](cfg), f.record)
	}
	return o, f
}

func (f *Fake) record(_ context.Context, d queue.Dispatched) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.jobs = append(f.jobs, d)
	return nil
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
