package core

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
)

// Lazy initializes a value once on demand and releases it on Close.
// A Lazy must not be copied after first use.
type Lazy[T any] struct {
	mu      sync.Mutex
	flight  chan struct{}
	initFn  func(context.Context) (T, error)
	closeFn func(T) error
	ptr     atomic.Pointer[T]
}

// NewLazy returns a Lazy resource initialized by init and optionally cleaned up by closeFn.
// The initializer receives the first caller's context. Avoid using its lifetime
// to control a long-lived resource. Call Close during shutdown after users drain.
func NewLazy[T any](init func(context.Context) (T, error), closeFn func(T) error) *Lazy[T] {
	return &Lazy[T]{initFn: init, closeFn: closeFn}
}

// Get returns the initialized value, calling init on first use or after an error
// or Close. A caller waiting for another operation may cancel its wait via ctx.
func (l *Lazy[T]) Get(ctx context.Context) (T, error) {
	var zero T
	if l == nil {
		return zero, errors.New("gowuwu: nil Lazy")
	}
	if l.initFn == nil {
		return zero, errors.New("gowuwu: Lazy init function is nil")
	}
	if p := l.ptr.Load(); p != nil {
		return *p, nil
	}
	for {
		l.mu.Lock()
		if p := l.ptr.Load(); p != nil {
			l.mu.Unlock()
			return *p, nil
		}
		if err := ctx.Err(); err != nil {
			l.mu.Unlock()
			return zero, err
		}
		if pending := l.flight; pending != nil {
			l.mu.Unlock()
			select {
			case <-pending:
			case <-ctx.Done():
				return zero, ctx.Err()
			}
			continue
		}
		l.flight = make(chan struct{})
		l.mu.Unlock()
		break
	}
	defer l.finish()
	v, err := l.initFn(ctx)
	if err != nil {
		return zero, err
	}
	l.ptr.Store(&v)
	return v, nil
}

// Close resets the Lazy state and invokes closeFn if the value is currently initialized.
// The caller must coordinate Close with ongoing use of values returned by Get.
func (l *Lazy[T]) Close() error {
	if l == nil {
		return nil
	}
	var p *T
	for {
		l.mu.Lock()
		if pending := l.flight; pending != nil {
			l.mu.Unlock()
			<-pending
			continue
		}
		p = l.ptr.Swap(nil)
		if p == nil || l.closeFn == nil {
			l.mu.Unlock()
			return nil
		}
		l.flight = make(chan struct{})
		l.mu.Unlock()
		break
	}
	defer l.finish()
	return l.closeFn(*p)
}

func (l *Lazy[T]) finish() {
	l.mu.Lock()
	close(l.flight)
	l.flight = nil
	l.mu.Unlock()
}
