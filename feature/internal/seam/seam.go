// Package seam lets featuretest decide the answers of package feature.
package seam

import "sync"

// Fake holds the answers a test sets, by the name of the flag. Its zero value and nil hold
// none.
type Fake struct{ answers sync.Map }

// Set makes answer the one of the flag for every scope.
func (f *Fake) Set(flag string, answer any) { f.answers.Store(flag, answer) }

// Answer returns the answer set for the flag.
func (f *Fake) Answer(flag string) (any, bool) {
	if f == nil {
		return nil, false
	}
	return f.answers.Load(flag)
}

// Use makes a *feature.Config use f. Package feature defines it.
var Use func(cfg any, f *Fake)
