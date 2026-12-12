package core

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
)

type pendingBroker struct {
	*MemoryBroker
	started chan pendingSetup
	stopped int
}

type pendingSetup struct {
	ctx     context.Context
	release chan error
}

func (b *pendingBroker) Subscribe(ctx context.Context, _ string, deliver func([]byte)) (func(), error) {
	setup := pendingSetup{ctx, make(chan error, 1)}
	b.started <- setup
	// A remote adapter may finish setup even after cancellation.
	if err := <-setup.release; err != nil {
		return nil, err
	}
	deliver([]byte("ready"))
	return func() { b.stopped++ }, nil
}

func TestFanoutCancelDuringSetup(t *testing.T) {
	for _, tc := range []struct {
		name       string
		keepSecond bool
		lateErr    error
	}{
		{name: "last waiter"},
		{name: "late failure", lateErr: errors.New("offline")},
		{name: "second waiter remains", keepSecond: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				remote := &pendingBroker{MemoryBroker: NewMemoryBroker(), started: make(chan pendingSetup, 2)}
				fan := Fanout(remote)
				ctx, cancel := context.WithCancel(t.Context())
				first := make(chan error, 1)
				go func() {
					u, err := fan.Subscribe(ctx, "events", func([]byte) { t.Error("canceled subscriber received a delivery") })
					if u != nil {
						u()
					}
					first <- err
				}()
				shared := <-remote.started
				second := make(chan func(), 1)
				deliveries := 0
				subscribe := func() {
					u, err := fan.Subscribe(t.Context(), "events", func([]byte) { deliveries++ })
					if err != nil {
						t.Errorf("second Subscribe: %v", err)
					}
					second <- u
				}
				if tc.keepSecond {
					go subscribe()
					synctest.Wait()
				}
				cancel()
				synctest.Wait()
				select {
				case err := <-first:
					if !errors.Is(err, context.Canceled) {
						t.Errorf("first Subscribe = %v", err)
					}
				default:
					t.Error("first subscriber still waiting after cancellation")
				}
				if (shared.ctx.Err() == nil) != tc.keepSecond {
					t.Errorf("shared context error = %v", shared.ctx.Err())
				}
				if tc.keepSecond {
					shared.release <- nil
				} else {
					go subscribe()
					retry := <-remote.started
					shared.release <- tc.lateErr
					synctest.Wait()
					retry.release <- nil
				}
				u := <-second
				if u != nil {
					u()
				}
				want := 1
				if !tc.keepSecond && tc.lateErr == nil {
					want++
				}
				if remote.stopped != want || deliveries != 1 {
					t.Errorf("unsubscribes = %d, want %d, deliveries = %d, want 1", remote.stopped, want, deliveries)
				}
			})
		})
	}
}
