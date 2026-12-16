package origotest

import (
	"sync"
	"time"

	"github.com/go-origo/origo"
)

// Clock is a clock a test sets and moves by hand. An app gets it with WithClock:
// core.Now then returns its time in every invocation, on every channel, and so
// do the database timestamps of a module that leaves db.Config.Now unset.
//
// It is safe for concurrent use, so a test may move it while commands run.
type Clock struct {
	mu  sync.Mutex
	now time.Time
}

// FreezeTime returns a Clock stopped at at. It moves only with Set and Travel.
func FreezeTime(at time.Time) *Clock {
	return &Clock{now: at}
}

// Now returns the clock's time.
func (c *Clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

// Set moves the clock to at, forward or back.
func (c *Clock) Set(at time.Time) {
	c.mu.Lock()
	c.now = at
	c.mu.Unlock()
}

// Travel moves the clock by d, back when d is negative, and returns the new time.
func (c *Clock) Travel(d time.Duration) time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
	return c.now
}

// WithClock makes c the app's clock (origo.Config.Clock), also when the app sets
// one in Configure. It panics if c is nil.
func WithClock(c *Clock) Option {
	if c == nil {
		panic("origotest: WithClock needs a clock: make one with FreezeTime")
	}
	return func(cfg *origo.Config) {
		cfg.Clock = c.Now
	}
}
