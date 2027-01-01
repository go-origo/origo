package ws

import (
	"context"
	"errors"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"time"
)

func (s *Server) serve(r *http.Request, keys []string, c *conn) {
	defer c.nc.Close()
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()

	// On drain, stop reading once no call is running; calls still answer until ctx ends.
	var (
		mu       sync.Mutex
		active   int
		draining bool
		idle     = make(chan struct{})
		calls    = map[string]inflight{} // calls with an id, for $cancel
	)
	// $unsubscribe still runs while draining, so active can reach 0 more than once.
	closeIdle := sync.OnceFunc(func() { close(idle) })
	go func() {
		select {
		case <-ctx.Done():
		case <-s.drain:
			mu.Lock()
			draining = true
			// Streams usually never end on their own: stop them so the drain can finish.
			for _, call := range calls {
				if call.stream {
					call.cancel()
				}
			}
			if active == 0 {
				closeIdle()
			}
			mu.Unlock()
			select {
			case <-idle:
			case <-ctx.Done():
			}
		}
		c.stop()
	}()
	if c.idleTimeout > 0 { // NoTimeout: no idle close, so nothing to keep alive
		go func() {
			t := time.NewTicker(c.idleTimeout / 2)
			defer t.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-t.C:
					if c.write(opPing, nil) != nil {
						cancel()
						return
					}
				}
			}
		}()
	}

	var wg sync.WaitGroup
	var revoked atomic.Bool
	if len(keys) > 0 {
		w := s.watched.add(keys, func() {
			revoked.Store(true)
			cancel()
			c.stop()
		})
		wg.Go(func() { s.watch(ctx, w) })
	}
	var subs *connSubs
	if len(s.topics) > 0 {
		subs = newConnSubs(s.cfg.MaxPending, cancel, c.stop)
		subs.deflate = c.deflate
		wg.Go(func() {
			for {
				select {
				case <-ctx.Done():
					return
				case frame := <-subs.outbound:
					if c.write(frame.op, frame.payload) != nil {
						cancel()
						c.stop()
						return
					}
				}
			}
		})
	}
	sem := make(chan struct{}, s.cfg.MaxInFlight)
	writeMessage := func(op byte, payload []byte) bool {
		if c.writeMessage(op, payload) != nil {
			cancel()
			return false
		}
		return true
	}
	var readErr error
loop:
	for ctx.Err() == nil {
		op, msg, err := c.readMessage()
		if err != nil {
			readErr = err
			break
		}
		req, err := parseRequest(msg)
		if err != nil {
			if !writeMessage(op, encodeError(req.ID, err)) {
				break
			}
			continue
		}
		if req.Method == methodsMethod && !s.cfg.DisableMethods {
			if !writeMessage(op, reply(req.ID, "output", s.list)) {
				break
			}
			continue
		}
		if req.Method == cancelMethod {
			key, err := parseCancel(req.Input)
			if err == nil {
				mu.Lock()
				if call, ok := calls[key]; ok {
					call.cancel()
				}
				mu.Unlock()
			}
			payload := reply(req.ID, "output", []byte("null"))
			if err != nil {
				payload = encodeError(req.ID, err)
			}
			if !writeMessage(op, payload) {
				break
			}
			continue
		}
		if req.Method == topicsMethod && !s.cfg.DisableMethods {
			if !writeMessage(op, reply(req.ID, "output", s.topicsList)) {
				break
			}
			continue
		}
		var (
			m     *method
			isSub bool
			isUn  bool
		)
		switch req.Method {
		case subscribeMethod:
			if subs == nil {
				if !writeMessage(op, encodeError(req.ID, errUnknownTopic)) {
					break loop
				}
				continue
			}
			isSub = true
		case unsubscribeMethod:
			if subs == nil {
				if !writeMessage(op, encodeError(req.ID, errUnknownTopic)) {
					break loop
				}
				continue
			}
			isUn = true
		default:
			m = s.methods[req.Method]
			if m == nil {
				if !writeMessage(op, encodeError(req.ID, errUnknownMethod)) {
					break loop
				}
				continue
			}
		}
		mu.Lock()
		if (draining || s.draining()) && !isUn {
			mu.Unlock()
			if !writeMessage(op, encodeError(req.ID, errShuttingDown)) {
				break
			}
			continue
		}
		key := callKey(req.ID)
		if _, dup := calls[key]; dup && key != "" && key != "null" {
			mu.Unlock()
			if !writeMessage(op, encodeError(req.ID, errDuplicateID)) {
				break
			}
			continue
		}
		select {
		case sem <- struct{}{}:
		default:
			mu.Unlock()
			if !writeMessage(op, encodeError(req.ID, errBusy)) {
				break loop
			}
			continue
		}
		active++
		callCtx, cancelCall := context.WithCancel(ctx)
		if key != "" && key != "null" {
			calls[key] = inflight{cancel: cancelCall, stream: m != nil && m.cmd.Stream}
		}
		mu.Unlock()
		wg.Go(func() {
			defer cancelCall()
			var final []byte
			switch {
			case isSub:
				// The subscription outlives the call, so it is bound to the connection.
				final = s.handleSubscribe(ctx, r, op, req, subs)
			case isUn:
				final = s.handleUnsubscribe(req, subs)
			case m.cmd.Stream:
				final = s.stream(callCtx, r, m, req, func(b []byte) bool { return writeMessage(op, b) })
			default:
				final = s.call(callCtx, r, m, req)
			}
			// Forget the id before the final reply, so the client can reuse it as soon as it reads it.
			mu.Lock()
			if key != "" && key != "null" {
				delete(calls, key)
			}
			mu.Unlock()
			writeMessage(op, final)
			mu.Lock()
			<-sem
			active--
			if draining && active == 0 {
				closeIdle()
			}
			mu.Unlock()
		})
	}
	shutdown := r.Context().Err() != nil || s.draining()
	cancel()
	if revoked.Load() {
		// Before the wait: nothing that a canceled call still writes may follow.
		_ = c.close(closePolicy, "connection revoked")
	}
	if subs != nil {
		subs.closeAll()
	}
	wg.Wait()

	var ce *closeError
	switch {
	case subs != nil && subs.slowConsumer.Load():
		_ = c.close(closeTryAgainLater, "slow consumer")
	case errors.Is(readErr, errPeerClosed):
	case shutdown:
		_ = c.close(closeGoingAway, "server shutting down")
	case errors.As(readErr, &ce):
		_ = c.close(ce.code, ce.reason)
	case isTimeout(readErr):
		_ = c.close(closeGoingAway, "idle timeout")
	}
}

type inflight struct {
	cancel context.CancelFunc
	stream bool
}

func isTimeout(err error) bool {
	ne, ok := errors.AsType[net.Error](err)
	return ok && ne.Timeout()
}
