package ws

import (
	"context"
	"errors"
	"net"
	"net/http"
	"sync"
	"time"
)

func (s *Server) serve(r *http.Request, c *conn) {
	defer c.nc.Close()
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()

	// On drain, stop reading once no call is running; calls still answer until ctx ends.
	var (
		mu       sync.Mutex
		active   int
		draining bool
		idle     = make(chan struct{})
	)
	go func() {
		select {
		case <-ctx.Done():
		case <-s.drain:
			mu.Lock()
			draining = true
			if active == 0 {
				close(idle)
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
	var subs *connSubs
	if len(s.topics) > 0 {
		subs = newConnSubs(s.cfg.MaxPending, cancel, c.stop)
		wg.Go(func() {
			for {
				select {
				case <-ctx.Done():
					return
				case frame := <-subs.outbound:
					if c.writeMessage(frame.op, frame.payload) != nil {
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
					break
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
		mu.Unlock()
		wg.Go(func() {
			var resp []byte
			switch {
			case isSub:
				resp = s.handleSubscribe(ctx, r, op, req, subs)
			case isUn:
				resp = s.handleUnsubscribe(req, subs)
			default:
				resp = s.call(ctx, r, m, req)
			}
			writeMessage(op, resp)
			mu.Lock()
			<-sem
			active--
			if draining && active == 0 {
				close(idle)
			}
			mu.Unlock()
		})
	}
	shutdown := r.Context().Err() != nil || s.draining()
	cancel()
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

func isTimeout(err error) bool {
	ne, ok := errors.AsType[net.Error](err)
	return ok && ne.Timeout()
}
