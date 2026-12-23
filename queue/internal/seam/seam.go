// Package seam lets queuetest replace the storage of package queue.
package seam

import "context"

// Fake receives jobs instead of the database.
type Fake struct {
	// Fakes reports whether it takes the job of this name.
	Fakes func(job string) bool
	// Insert receives a queue.Dispatched, after the commit of a transaction.
	Insert func(ctx context.Context, dispatched any) error
	// Attempt runs a job once and returns its queue.Outcome, the wait of a snooze, and the
	// error. Package queue sets it when the app is built.
	Attempt func(ctx context.Context, job string, in any, number int) (outcome any, wait int64, err error)
}

// Set makes a *queue.Config use f. Package queue defines it.
var Set func(cfg any, f *Fake)
