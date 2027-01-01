package ws

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/channel"
	"github.com/go-origo/origo/internal/commit"
)

const (
	// closeTopic carries the keys of connections to close. No event has this name:
	// they can't start with '$'.
	closeTopic = "$ws.close"
	// recheckEvery bounds how long a connection outlives its keys when no close
	// reached it: the session expired, or the broker lost the message.
	recheckEvery = time.Minute
	// listenTimeout bounds one attempt to subscribe to closeTopic.
	listenTimeout = 10 * time.Second
	// publishTimeout bounds how long a close waits for the broker.
	publishTimeout = 3 * time.Second

	// appPrefix keeps the app's keys apart from those of package channel.
	appPrefix = "app:"
)

// CloseConnections closes, with code 1008, the WebSocket connections that
// Config.ConnectionKeys gave any of keys, such as those of a user whose tokens were
// revoked. Their subscriptions end and their running calls are canceled, the calling
// command included if it runs on one of them.
//
// It reaches the other instances of the app through origo.Config.Broker, also from a
// process without the ws channel, such as a worker. Without a Broker it closes only the
// connections of this process. In a database transaction it runs after the commit.
//
// Revoke first and close after: a client reconnects at once, and must then be refused.
// ctx must be from a command, middleware or mounted handler of the app.
func CloseConnections(ctx context.Context, keys ...string) error {
	v, _ := core.AppValue(ctx, channel.CloseConnectionsKey{})
	closeKey, ok := v.(func(context.Context, string) error)
	if !ok {
		return errors.New("ws: CloseConnections needs the ctx of an app with a ws channel or a Broker")
	}
	run := func(ctx context.Context) error {
		var errs []error
		for _, key := range keys {
			if key != "" {
				errs = append(errs, closeKey(ctx, appPrefix+key))
			}
		}
		return errors.Join(errs...)
	}
	if b := commit.From(ctx); b != nil {
		return b.Defer(ctx, run)
	}
	return run(ctx)
}

// Closer returns the function origo stores in the app for CloseConnections and
// origo/session. s is nil in an app without the ws channel, broker in one without a Broker.
func Closer(_ channel.Key, s *Server, broker core.Broker) func(context.Context, string) error {
	return func(ctx context.Context, key string) error {
		if s != nil { // not only through the broker, which may be down
			s.watched.close(key)
		}
		if broker == nil {
			return nil
		}
		ctx, cancel := context.WithTimeout(ctx, publishTimeout)
		defer cancel()
		if err := broker.Publish(ctx, closeTopic, []byte(key)); err != nil {
			return fmt.Errorf("ws: close connections on other instances: %w", err)
		}
		return nil
	}
}

// watched holds the connections that have keys.
type watched struct {
	mu        sync.Mutex
	conns     map[string]map[*watch]struct{}
	listening bool // subscribed to closeTopic, or trying to
	unsub     func()
}

type watch struct {
	keys    []string
	revoke  func()
	recheck chan struct{}
}

func (ws *watched) add(keys []string, revoke func()) *watch {
	w := &watch{keys: keys, revoke: revoke, recheck: make(chan struct{}, 1)}
	ws.mu.Lock()
	defer ws.mu.Unlock()
	if ws.conns == nil {
		ws.conns = map[string]map[*watch]struct{}{}
	}
	for _, key := range w.keys {
		if ws.conns[key] == nil {
			ws.conns[key] = map[*watch]struct{}{}
		}
		ws.conns[key][w] = struct{}{}
	}
	return w
}

func (ws *watched) remove(w *watch) {
	ws.mu.Lock()
	defer ws.mu.Unlock()
	for _, key := range w.keys {
		delete(ws.conns[key], w)
		if len(ws.conns[key]) == 0 {
			delete(ws.conns, key)
		}
	}
}

func (ws *watched) close(key string) {
	ws.mu.Lock()
	conns := slices.Collect(maps.Keys(ws.conns[key]))
	ws.mu.Unlock()
	for _, w := range conns {
		w.revoke()
	}
}

func (ws *watched) recheckAll() {
	ws.mu.Lock()
	defer ws.mu.Unlock()
	for key, conns := range ws.conns {
		for w := range conns {
			if key != w.keys[0] { // once for each connection, not for each of its keys
				continue
			}
			select {
			case w.recheck <- struct{}{}:
			default:
			}
		}
	}
}

// listen subscribes to the closes of other instances, unless that is done or under way.
// It does not wait: a broker that is down must not stop connections, which are rechecked
// once it is up and every recheckEvery until then.
func (s *Server) listen(ctx context.Context) {
	if s.broker == nil {
		return
	}
	s.watched.mu.Lock()
	defer s.watched.mu.Unlock()
	if s.watched.listening || s.draining() {
		return
	}
	s.watched.listening = true
	go func() {
		// The subscription outlives the connection that asked for it, and a broker may
		// tie it to ctx: only an attempt that takes too long is canceled.
		ctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
		timeout := time.AfterFunc(listenTimeout, cancel)
		unsub, err := s.broker.Subscribe(ctx, closeTopic, func(key []byte) { s.watched.close(string(key)) })
		timeout.Stop()
		s.watched.mu.Lock()
		if err != nil {
			cancel()
			s.watched.listening = false
			s.watched.mu.Unlock()
			slog.ErrorContext(ctx, "ws: subscribe to connection closes", "error", err)
			return
		}
		s.watched.unsub = func() { unsub(); cancel() }
		s.watched.mu.Unlock()
		if s.draining() {
			s.stopListening()
			return
		}
		s.watched.recheckAll() // a close may have been missed meanwhile
	}()
}

func (s *Server) stopListening() {
	s.watched.mu.Lock()
	unsub := s.watched.unsub
	s.watched.unsub = nil
	s.watched.mu.Unlock()
	if unsub != nil {
		unsub()
	}
}

// connectionKeys returns the keys of the connection of ctx, the handshake's or a checked one.
func (s *Server) connectionKeys(ctx context.Context, sess channel.ConnectionSession) []string {
	var keys []string
	if sess.ID != "" {
		keys = append(keys, channel.SessionConnections(sess.ID))
	}
	if sess.User != "" {
		keys = append(keys, channel.UserConnections(sess.User))
	}
	if s.cfg.ConnectionKeys != nil {
		for _, key := range s.cfg.ConnectionKeys(ctx) {
			if key != "" {
				keys = append(keys, appPrefix+key)
			}
		}
	}
	return keys
}

// watch revokes w when a key of it no longer holds, until ctx is done, and then removes
// it. Its first check comes after w was added, so that a logout during the handshake is
// seen by this or by close.
func (s *Server) watch(ctx context.Context, w *watch) {
	defer s.watched.remove(w)
	t := time.NewTicker(s.recheckEvery)
	defer t.Stop()
	for {
		s.listen(ctx)
		if !s.holds(ctx, w.keys) {
			w.revoke()
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-w.recheck:
		case <-t.C:
		}
	}
}

// holds reports whether the connection still has all its keys. When that can't be told,
// it does: a store that is down for a moment must not close every connection.
func (s *Server) holds(ctx context.Context, keys []string) (ok bool) {
	// This runs outside the handler, so a panic would end the process.
	defer func() {
		if p := recover(); p != nil {
			slog.ErrorContext(ctx, "ws: checking a connection", "error", fmt.Errorf("panic: %v", p))
			ok = true
		}
	}()
	sess, _ := ctx.Value(channel.ConnectionSessionKey{}).(channel.ConnectionSession)
	if sess.Check != nil {
		checked, valid, err := sess.Check(ctx)
		if err != nil {
			if ctx.Err() == nil {
				slog.WarnContext(checked, "ws: checking the session of a connection", "error", err)
			}
			return true
		}
		if !valid {
			return false
		}
		ctx = checked
	}
	now := s.connectionKeys(ctx, sess)
	return !slices.ContainsFunc(keys, func(key string) bool { return !slices.Contains(now, key) })
}
