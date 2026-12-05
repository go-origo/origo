package core

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
)

func TestLazyLifecycleAndRetry(t *testing.T) {
	ctx := context.Background()
	errInit := errors.New("init failed")
	errClose := errors.New("close failed")

	var inits, closes atomic.Int32
	var shouldFail atomic.Bool
	shouldFail.Store(true)

	l := NewLazy(func(context.Context) (int, error) {
		n := int(inits.Add(1))
		if shouldFail.Load() {
			return 0, errInit
		}
		return n * 10, nil
	}, func(v int) error {
		closes.Add(1)
		if v == 30 {
			return errClose
		}
		return nil
	})

	// Close before init is a no-op.
	if err := l.Close(); err != nil || closes.Load() != 0 {
		t.Fatalf("early Close = %v, closes=%d", err, closes.Load())
	}

	// Failed init does not mark ready, allowing clean retry.
	if v, err := l.Get(ctx); !errors.Is(err, errInit) || v != 0 {
		t.Fatalf("first Get = %d, %v, want 0, %v", v, err, errInit)
	}
	shouldFail.Store(false)
	if v, err := l.Get(ctx); err != nil || v != 20 {
		t.Fatalf("retry Get = %d, %v, want 20, nil", v, err)
	}
	if v, err := l.Get(ctx); err != nil || v != 20 || inits.Load() != 2 {
		t.Fatalf("cached Get = %d, %v, inits=%d", v, err, inits.Load())
	}

	// Close runs closeFn once and resets state so next Get re-initializes.
	if err := l.Close(); err != nil || closes.Load() != 1 {
		t.Fatalf("Close = %v, closes=%d", err, closes.Load())
	}
	if err := l.Close(); err != nil || closes.Load() != 1 {
		t.Fatalf("second Close = %v, closes=%d", err, closes.Load())
	}
	if v, err := l.Get(ctx); err != nil || v != 30 {
		t.Fatalf("reinit Get = %d, %v, want 30, nil", v, err)
	}
	if err := l.Close(); !errors.Is(err, errClose) || closes.Load() != 2 {
		t.Fatalf("failing Close = %v, closes=%d", err, closes.Load())
	}
}

func TestLazyEdgeCasesAndPanicSafety(t *testing.T) {
	ctx := context.Background()

	var nilLazy *Lazy[string]
	if _, err := nilLazy.Get(ctx); err == nil {
		t.Fatal("nil Lazy Get succeeded")
	}
	if err := nilLazy.Close(); err != nil {
		t.Fatalf("nil Lazy Close = %v", err)
	}

	noInit := NewLazy[int](nil, nil)
	if _, err := noInit.Get(ctx); err == nil {
		t.Fatal("nil init Get succeeded")
	}
	if err := noInit.Close(); err != nil {
		t.Fatalf("noInit Close = %v", err)
	}

	// Nil closeFn is safe.
	noClose := NewLazy(func(context.Context) (string, error) { return "ok", nil }, nil)
	if v, err := noClose.Get(ctx); err != nil || v != "ok" {
		t.Fatalf("noClose Get = %q, %v", v, err)
	}
	if err := noClose.Close(); err != nil {
		t.Fatalf("noClose Close = %v", err)
	}

	// Panics inside init or close must release the mutex cleanly.
	var panicInit atomic.Bool
	panicInit.Store(true)
	p := NewLazy(func(context.Context) (int, error) {
		if panicInit.Load() {
			panic("init boom")
		}
		return 7, nil
	}, func(int) error {
		panic("close boom")
	})

	func() {
		defer func() { _ = recover() }()
		_, _ = p.Get(ctx)
	}()
	panicInit.Store(false)
	if v, err := p.Get(ctx); err != nil || v != 7 {
		t.Fatalf("Get after init panic = %d, %v", v, err)
	}
	func() {
		defer func() { _ = recover() }()
		_ = p.Close()
	}()
	if v, err := p.Get(ctx); err != nil || v != 7 {
		t.Fatalf("Get after close panic = %d, %v", v, err)
	}
}

func TestLazyZeroAllocFastPathAndConcurrency(t *testing.T) {
	ctx := context.Background()
	var inits atomic.Int32
	l := NewLazy(func(context.Context) (int, error) {
		return int(inits.Add(1)), nil
	}, func(int) error { return nil })

	var wg sync.WaitGroup
	for range 32 {
		wg.Go(func() {
			for range 100 {
				v, err := l.Get(ctx)
				if err != nil || v != 1 {
					t.Errorf("concurrent Get = %d, %v", v, err)
				}
			}
		})
	}
	wg.Wait()
	if inits.Load() != 1 {
		t.Fatalf("concurrent inits = %d, want 1", inits.Load())
	}

	allocs := testing.AllocsPerRun(1000, func() {
		v, err := l.Get(ctx)
		if err != nil || v != 1 {
			t.Fatalf("Get = %d, %v", v, err)
		}
	})
	if allocs != 0 {
		t.Fatalf("steady-state Get allocated %v times, want 0", allocs)
	}

	// Concurrent Get and Close must remain race-free.
	for range 16 {
		wg.Go(func() {
			for range 50 {
				_, _ = l.Get(ctx)
			}
		})
	}
	for range 4 {
		wg.Go(func() {
			for range 50 {
				_ = l.Close()
			}
		})
	}
	wg.Wait()
}

func TestLazyWaiterCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		l := NewLazy(func(context.Context) (int, error) {
			<-release
			return 42, nil
		}, nil)
		first := make(chan int, 1)
		go func() {
			v, _ := l.Get(t.Context())
			first <- v
		}()
		synctest.Wait()
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		waiter := make(chan error, 1)
		go func() {
			_, err := l.Get(ctx)
			waiter <- err
		}()
		synctest.Wait()
		cancel()
		synctest.Wait()
		select {
		case err := <-waiter:
			if !errors.Is(err, context.Canceled) {
				t.Errorf("waiting Get = %v", err)
			}
		default:
			t.Error("waiting Get did not return after cancellation")
		}
		close(release)
		if got := <-first; got != 42 {
			t.Fatalf("first Get = %d", got)
		}
	})
}

func TestLazyConcurrentGetAndClose(t *testing.T) {
	var created, released atomic.Int32
	l := NewLazy(func(context.Context) (int32, error) {
		return created.Add(1), nil
	}, func(int32) error {
		released.Add(1)
		return nil
	})
	var workers sync.WaitGroup
	for range 8 {
		workers.Go(func() {
			for range 100 {
				if v, err := l.Get(t.Context()); v == 0 || err != nil {
					t.Errorf("Get = %d, %v", v, err)
				}
				if err := l.Close(); err != nil {
					t.Error(err)
				}
			}
		})
	}
	workers.Wait()
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	if created.Load() != released.Load() {
		t.Fatalf("initialized = %d, released = %d", created.Load(), released.Load())
	}
}
