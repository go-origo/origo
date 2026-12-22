package session

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/channel"
	"github.com/go-origo/origo/session/internal/testhook"
)

type ctxKey = channel.BrowserSessionKey

// session is the session of one request.
type session struct {
	mu      sync.Mutex
	st      *state // the module state; nil for a synthetic test session
	token   string // in the browser's cookie
	id      string // hashToken(token)
	user    string
	created time.Time // zero until the first save
	seen    time.Time
	data    map[string]jsontext.Value
	// Flash data: old ends with this request, fresh with the next one that uses
	// the session.
	old, fresh map[string]bool

	invalidated bool   // Invalidate was called, even if new data followed
	loaded      bool   // the request brought it
	stored      bool   // the store has it under id
	drop        string // original ID to retire
	dirty       bool
	used        bool  // the app read or changed it
	locked      error // why it can't change any more
	err         error // a change that failed, and so fails the response
}

func newSession() *session {
	s := &session{data: map[string]jsontext.Value{}, old: map[string]bool{}, fresh: map[string]bool{}}
	s.renew()
	return s
}

// renew gives s a new ID.
func (s *session) renew() {
	if s.stored {
		s.drop = s.id
	}
	s.stored = false
	s.token = newToken()
	s.id = hashToken(s.token)
}

func (s *session) clear() {
	clear(s.data)
	clear(s.old)
	clear(s.fresh)
	s.user = ""
}

type initialIDKey struct{}

func init() {
	testhook.Inspect = func(ctx context.Context, key string) (flashed, regenerated, invalidated bool) {
		initial, _ := ctx.Value(initialIDKey{}).(string)
		read(ctx, func(s *session) {
			flashed = s.fresh[key]
			regenerated = initial != "" && initial != s.id
			invalidated = s.invalidated
		})
		return
	}
	testhook.Start = func(ctx context.Context, values map[string]any) (context.Context, error) {
		s := newSession()
		for k, v := range values {
			s.set(k, v)
		}
		ctx = context.WithValue(ctx, initialIDKey{}, s.id)
		return context.WithValue(ctx, ctxKey{}, s), s.err
	}
}

// from returns the session of ctx, or nil. The HTTP middleware also wraps the MCP
// endpoint, whose commands have none.
func from(ctx context.Context) *session {
	s, _ := ctx.Value(ctxKey{}).(*session)
	if s == nil {
		return nil
	}
	switch core.Current(ctx).Channel {
	case "", "http", "ws": // "" is a nested Call, or code outside a command
		if s.revalidate(ctx) {
			return s
		}
	}
	return nil
}

// revalidate ends a hijacked WebSocket snapshot when its session expired or, for a
// server-side store, was removed or rotated after the handshake. A WebSocket call
// never saves the session, so without this check logout and rotation elsewhere
// leave the connection authenticated until it closes. It reports false when the
// store can't answer: ctx has no session then, and the snapshot stays for later.
func (s *session) revalidate(ctx context.Context) bool {
	s.mu.Lock()
	if !errors.Is(s.locked, ErrReadOnly) || s.st == nil || !s.loaded {
		s.mu.Unlock()
		return true
	}
	st, id, user := s.st, s.id, s.user
	created, seen := s.created, s.seen
	s.mu.Unlock()
	var valid bool
	if st.store == nil {
		// Cookie driver: the data is in the cookie, so expiry is all there is to check.
		valid = core.Now(ctx).Before(st.expiry(created, seen))
	} else if raw, ok, err := st.store.Read(ctx, id); err != nil {
		slog.WarnContext(ctx, "session: revalidating a WebSocket session", "id", id, "error", err)
		return false
	} else if ok {
		p, err := st.decode(id, raw)
		if err == nil && p.User == user {
			valid = core.Now(ctx).Before(st.expiry(time.UnixMilli(p.Created), time.UnixMilli(p.Seen)))
		}
	}
	if valid {
		return true
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if errors.Is(s.locked, ErrReadOnly) && s.id == id && s.loaded {
		s.clear()
		s.token, s.id = "", ""
		s.loaded, s.stored = false, false
		s.created = time.Time{}
	}
	return true
}

// read runs f on the session of ctx, if any.
func read(ctx context.Context, f func(*session)) {
	if s := from(ctx); s != nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.used = true
		f(s)
	}
}

// change runs f, which changes it, on the session of ctx.
func change(ctx context.Context, f func(*session)) error {
	s := from(ctx)
	if s == nil {
		return ErrNoSession
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.locked != nil {
		return s.locked
	}
	s.used, s.dirty = true, true
	f(s)
	return nil
}

// try is change for the functions that return no error.
func try(ctx context.Context, f func(*session)) {
	if err := change(ctx, f); err != nil && !errors.Is(err, ErrNoSession) {
		slog.ErrorContext(ctx, "session: a change is lost", "error", err)
	}
}

func (s *session) set(key string, value any) {
	raw, err := channel.MarshalJSON(value)
	if err != nil {
		s.err = errors.Join(s.err, fmt.Errorf("session: encode %q: %w", key, err))
		return
	}
	s.remove(key) // its flash marks
	s.data[key] = raw
}

func (s *session) remove(key string) {
	delete(s.data, key)
	delete(s.old, key)
	delete(s.fresh, key)
}

func decode[T any](raw []byte) (T, bool) {
	var v, zero T
	if raw == nil || channel.UnmarshalJSON(raw, &v) != nil {
		return zero, false
	}
	return v, true
}

// HasSession reports whether ctx has a session: on HTTP and WebSocket, also before
// anything is stored in it.
func HasSession(ctx context.Context) bool { return from(ctx) != nil }

// Value returns the value stored under key and whether there is one that decodes
// into T.
func Value[T any](ctx context.Context, key string) (T, bool) {
	var raw []byte
	read(ctx, func(s *session) { raw = s.data[key] })
	return decode[T](raw)
}

// ValueOr returns the value stored under key, or fallback when Value finds none.
func ValueOr[T any](ctx context.Context, key string, fallback T) T {
	if v, ok := Value[T](ctx, key); ok {
		return v
	}
	return fallback
}

// Has reports whether something is stored under key.
func Has(ctx context.Context, key string) bool {
	ok := false
	read(ctx, func(s *session) { _, ok = s.data[key] })
	return ok
}

// Missing reports whether key is absent.
func Missing(ctx context.Context, key string) bool { return !Has(ctx, key) }

// Put stores value under key, as JSON, until the session ends.
func Put(ctx context.Context, key string, value any) {
	try(ctx, func(s *session) { s.set(key, value) })
}

// Pull is Value, and removes the value.
func Pull[T any](ctx context.Context, key string) (T, bool) {
	v, ok := Value[T](ctx, key)
	Forget(ctx, key)
	return v, ok
}

// Forget removes what is stored under keys.
func Forget(ctx context.Context, keys ...string) {
	if !slices.ContainsFunc(keys, func(k string) bool { return Has(ctx, k) }) {
		return
	}
	try(ctx, func(s *session) {
		for _, k := range keys {
			s.remove(k)
		}
	})
}

// Flush removes everything, the user of SetUser included, and keeps the session. To
// log out use Invalidate, which also ends the session's ID.
func Flush(ctx context.Context) { try(ctx, (*session).clear) }

// Increment adds by, which may be negative, to the integer stored under key and
// returns the result. A missing key counts as 0; anything else than an integer fails
// the response.
func Increment(ctx context.Context, key string, by int64) int64 {
	return adjust(ctx, key, by, false)
}

// Decrement subtracts by from the integer under key, with the same checks as Increment.
func Decrement(ctx context.Context, key string, by int64) int64 { return adjust(ctx, key, by, true) }

func adjust(ctx context.Context, key string, by int64, subtract bool) int64 {
	var n int64
	try(ctx, func(s *session) {
		raw, exists := s.data[key]
		v, ok := decode[int64](raw)
		var overflow bool
		if subtract {
			n = v - by
			overflow = by > 0 && n > v || by < 0 && n < v
		} else {
			n = v + by
			overflow = by > 0 && n < v || by < 0 && n > v
		}
		if exists && !ok || overflow {
			n, s.err = 0, errors.Join(s.err, fmt.Errorf("session: %q cannot be adjusted as an integer", key))
			return
		}
		s.data[key], _ = channel.MarshalJSON(n)
	})
	return n
}

// Flash stores value under key for the rest of this request and for the next one that
// uses the session: a message to show after a redirect.
func Flash(ctx context.Context, key string, value any) {
	try(ctx, func(s *session) {
		s.set(key, value)
		s.fresh[key] = true
	})
}

// Now stores value under key for the rest of this request only.
func Now(ctx context.Context, key string, value any) {
	try(ctx, func(s *session) {
		s.set(key, value)
		s.old[key] = true
	})
}

// Keep holds the flash data under keys, which an earlier request stored, for one more
// request.
func Keep(ctx context.Context, keys ...string) {
	try(ctx, func(s *session) {
		for _, k := range keys {
			if s.old[k] {
				delete(s.old, k)
				s.fresh[k] = true
			}
		}
	})
}

// Reflash is Keep for all flash data.
func Reflash(ctx context.Context) {
	try(ctx, func(s *session) {
		maps.Copy(s.fresh, s.old)
		clear(s.old)
	})
}

// ID returns the ID of the session: the hash of the cookie's token, under which the
// driver stores it, so it is safe to log. It is "" without a session. Regenerate
// changes it.
func ID(ctx context.Context) string {
	id := ""
	read(ctx, func(s *session) { id = s.id })
	return id
}

// UserID returns what SetUser stored, or "".
func UserID(ctx context.Context) string {
	id := ""
	read(ctx, func(s *session) { id = s.user })
	return id
}

// SetUser records that the session belongs to the user id, and regenerates its ID:
// call it when a login succeeds. The data stays, and the absolute lifetime starts
// again, so that a late login does not inherit the age of the anonymous session.
func SetUser(ctx context.Context, id string) error {
	return change(ctx, func(s *session) {
		s.renew()
		s.user = id
		s.created = time.Time{} // save sets it
	})
}

// Regenerate gives the session a new ID and cookie and ends the old ones, keeping
// the data and the absolute lifetime. Call it when what the session may do changes;
// SetUser changes the ID itself.
func Regenerate(ctx context.Context) error { return change(ctx, (*session).renew) }

// Invalidate ends the session and its data: it is the logout. What is stored after
// it starts a new one. The Cookie driver can only ask the browser to drop the
// cookie: a copy of it works until it expires.
func Invalidate(ctx context.Context) error {
	return change(ctx, func(s *session) {
		s.renew()
		s.clear()
		s.invalidated = true
		s.created = time.Time{}
	})
}
