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
	ready   atomic.Bool
	mu      sync.Mutex
	initFn  func(context.Context) (T, error)
	closeFn func(T) error
	ptr     atomic.Pointer[T]
}

// NewLazy returns a Lazy resource initialized by init and optionally cleaned up by closeFn.
func NewLazy[T any](init func(context.Context) (T, error), closeFn func(T) error) *Lazy[T] {
	return &Lazy[T]{initFn: init, closeFn: closeFn}
}

// Get returns the initialized value, calling init under a mutex on first use or after an error or Close.
func (l *Lazy[T]) Get(ctx context.Context) (T, error) {
	if l == nil {
		var zero T
		return zero, errors.New("gowuwu: nil Lazy")
	}
	if l.ready.Load() {
		if p := l.ptr.Load(); p != nil {
			return *p, nil
		}
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.ready.Load() {
		if p := l.ptr.Load(); p != nil {
			return *p, nil
		}
	}
	if l.initFn == nil {
		var zero T
		return zero, errors.New("gowuwu: Lazy init function is nil")
	}
	v, err := l.initFn(ctx)
	if err != nil {
		var zero T
		return zero, err
	}
	p := new(T)
	*p = v
	l.ptr.Store(p)
	l.ready.Store(true)
	return v, nil
}

// Close resets the Lazy state and invokes closeFn if the value is currently initialized.
func (l *Lazy[T]) Close() error {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.ready.Load() {
		return nil
	}
	p := l.ptr.Load()
	l.ready.Store(false)
	l.ptr.Store(nil)
	if l.closeFn != nil && p != nil {
		return l.closeFn(*p)
	}
	return nil
}
