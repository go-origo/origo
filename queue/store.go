package queue

import (
	"context"
	"time"

	"github.com/go-origo/origo/internal/drivers"
)

// Driver opens the Store of a QUEUE_DRIVER that is not built in. Driver packages, such as
// origo/queue/redis, export one, which importing them adds to Config.Drivers.
type Driver struct {
	// Name is the QUEUE_DRIVER value that selects the driver.
	Name string
	// Open returns the store at url without connecting. prefix is Config.Prefix. Its
	// error must not quote url. A Store that is also an io.Closer is closed with the app.
	Open func(url, prefix string) (Store, error)
	// Validate checks url without side effects, for env:check. Its error must not
	// quote url. It may be nil.
	Validate func(url string) error
}

// RegisterDriver adds d to the Config.Drivers of every app of the program, and returns d. A
// driver package calls it, so that importing the package is enough:
//
//	var Driver = queue.RegisterDriver(queue.Driver{...})
func RegisterDriver(d Driver) Driver {
	return drivers.Register(d, func(c *Config) *[]Driver { return &c.Drivers })
}

// Store keeps jobs outside the app's database, for the worker of this package, which
// decides about retries, time limits and what follows a job. queuetest.Run checks one. It
// may get more methods until this module is stable.
//
// A worker holds each job for a lease, which it renews as long as the job runs: one whose
// lease ended belongs to the next worker that asks. Processes share the store and its
// clock, and each method happens as a whole or not at all, whatever other processes do.
type Store interface {
	// Push stores jobs, all or none. It skips one whose UniqueKey is held, and a job
	// replaces the one with its DebounceKey that still waits.
	Push(ctx context.Context, jobs []Record) error
	// Reserve leases up to limit jobs of queue that are due, those whose lease ended
	// first, then by priority and age. It counts an attempt of each. A paused queue has
	// none.
	Reserve(ctx context.Context, queue string, limit int, lease time.Duration) ([]Reserved, error)
	// Renew makes the lease of job last for lease from now. It reports false, as Settle
	// does, when another worker has reserved the job since.
	Renew(ctx context.Context, job Reserved, lease time.Duration) (held bool, err error)
	// Settle ends the attempt of job and stores end.Next, in one step. When another
	// worker has the job it changes nothing and reports false, as when it is called again:
	// the worker does so after an error, since the store may have done it.
	Settle(ctx context.Context, job Reserved, end End) (held bool, err error)

	// Sizes counts the jobs of every queue that ever had one or was worked. A job whose
	// lease ended is Waiting.
	Sizes(ctx context.Context) ([]Size, error)
	// Pause keeps the jobs of queue from being reserved, or lets them.
	Pause(ctx context.Context, queue string, on bool) error
	// Clear deletes the jobs of queue that Sizes counts as Waiting or Delayed, and returns
	// how many.
	Clear(ctx context.Context, queue string) (int64, error)

	// Failed lists the jobs that failed last, the newest first. Failed jobs are kept until
	// Forget or Flush.
	Failed(ctx context.Context, limit int) ([]FailedJob, error)
	// Retry makes the failed job with the ID wait again, or all of them with 0. One that
	// has no attempt left gets another. It skips those whose UniqueKey is held.
	Retry(ctx context.Context, id int64) (RetryOutput, error)
	// Forget deletes the failed job with the ID, and reports whether there was one.
	Forget(ctx context.Context, id int64) (bool, error)
	// Flush deletes the jobs that failed at least olderThan ago, and returns how many.
	Flush(ctx context.Context, olderThan time.Duration) (int64, error)
}

// Record is a job to store.
type Record struct {
	Job, Queue string
	// Payload is what Reserve gives back, whatever its bytes are.
	Payload []byte
	// Priority is from 1, which runs first, to 4.
	Priority int
	// At is when the job may run at the earliest, at once when it has passed.
	At time.Time
	// Max is the number of its last attempt.
	Max int
	// UniqueKey, unless empty, is held by one job at a time: until that fails or is
	// deleted, or until it succeeds and UniqueUntil has passed.
	UniqueKey   string
	UniqueUntil time.Time
	// DebounceKey, unless empty, is that of the jobs which replace each other until one of
	// them is reserved. A positive DebounceLimit runs the last of them at most that long
	// after the first was stored, whatever its At.
	DebounceKey   string
	DebounceLimit time.Duration
}

// Reserved is a job that a worker holds.
type Reserved struct {
	// ID numbers the jobs of a store from 1.
	ID         int64
	Job, Queue string
	Payload    []byte
	// Attempt counts the reservations of the job, but not those that ended as Snoozed. It
	// is above Max when the worker of the last attempt did not end it.
	Attempt, Max int
	// Lease tells this reservation from the others of the job.
	Lease string
}

// End is how an attempt ended.
type End struct {
	// Outcome is Succeeded, which deletes the job, Retrying or Snoozed, which make it wait
	// until At, or Failed, which keeps it for Failed and Retry.
	Outcome Outcome
	At      time.Time
	// Error is the text of the error of Retrying and Failed.
	Error string
	// Next are the jobs that follow one that succeeded.
	Next []Record
}
