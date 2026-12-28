package session

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/channel"
)

// payload is what the store, or the cookie of the Cookie driver, holds.
type payload struct {
	ID      string                    `json:"id,omitzero"` // Cookie driver only
	User    string                    `json:"user,omitzero"`
	Created int64                     `json:"created"` // Unix milliseconds, as Seen
	Seen    int64                     `json:"seen"`
	Data    map[string]jsontext.Value `json:"data,omitzero"`
	Flash   []string                  `json:"flash,omitzero"`
}

const (
	// saveTimeout bounds a save, which goes on after the client left: a logout must
	// not depend on it waiting for the answer.
	saveTimeout = 10 * time.Second
	// readTimeout bounds the check of a WebSocket session: the call's ctx has no
	// deadline, so a stuck store would hold its MaxInFlight slot for good.
	readTimeout = 5 * time.Second
	// maxCookie is the length of name and value together that browsers accept.
	maxCookie = 4096
	// maxUserAgent bounds Record.UserAgent.
	maxUserAgent = 512
)

// middleware loads the session before next and saves it with the response headers.
//
// ponytail: it loads for every request that carries the cookie, also when next never
// looks at the session; load on first use if that traffic costs too much.
func (st *state) middleware(next http.Handler) http.Handler {
	withSession := st.cfg.CrossOrigin.Handler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s, err := st.load(r)
		if err != nil {
			core.ReportFailure(channel.Key{}, r.Context(), "session: load", err)
			writeProblem(w, r, http.StatusInternalServerError, internalProblem)
			return
		}
		rw := &writer{ResponseWriter: w, r: r, st: st, s: s}
		ctx := context.WithValue(r.Context(), ctxKey{}, s)
		ctx = context.WithValue(ctx, channel.CallContextKey{}, s.checked)
		if s.loaded {
			ctx = context.WithValue(ctx, channel.ConnectionSessionKey{}, channel.ConnectionSession{ID: s.id, User: s.user, Check: s.check})
		}
		inner := r.WithContext(ctx)
		// The router sets Pattern, for outer middleware to log; net/http removes the
		// temporary files of MultipartForm only from the request it made.
		defer func() { r.Pattern, r.MultipartForm = inner.Pattern, inner.MultipartForm }()
		next.ServeHTTP(rw, inner)
		if !rw.done {
			rw.save() //nolint:contextcheck // it uses the request's; net/http sends the headers when the handler returns
		}
	}))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if match, ok := r.Context().Value(channel.MCPMatchKey{}).(func(*http.Request) bool); ok && match(r) {
			next.ServeHTTP(w, r)
			return
		}
		if len(r.CookiesNamed(st.cfg.CookieName)) > 0 || st.cfg.CrossOrigin.Check(r) == nil {
			withSession.ServeHTTP(w, r)
			return
		}
		// The value hides the session of an app this one is mounted in.
		inner := r.WithContext(context.WithValue(r.Context(), ctxKey{}, struct{}{}))
		defer func() { r.Pattern, r.MultipartForm = inner.Pattern, inner.MultipartForm }()
		next.ServeHTTP(w, inner)
	})
}

// load returns the session of r's cookie, or a new one when there is none, it
// expired, or it can't be read. The ID of a new one never comes from the request.
func (st *state) load(r *http.Request) (*session, error) {
	s := newSession()
	s.st = st
	cookies := r.CookiesNamed(st.cfg.CookieName)
	if len(cookies) == 0 {
		return s, nil
	}
	s.sent = true
	c := cookies[0]
	var raw []byte
	var id string
	var err error
	if st.store == nil {
		if raw, err = base64.RawURLEncoding.DecodeString(c.Value); err != nil {
			return s, nil //nolint:nilerr // a cookie that is not ours is no session
		}
	} else {
		if len(c.Value) != tokenLen {
			return s, nil
		}
		id = hashToken(c.Value)
		var ok bool
		if raw, ok, err = st.store.Read(r.Context(), id); err != nil {
			return nil, err
		}
		if !ok {
			return s, nil
		}
	}
	p, err := st.decode(id, raw)
	if err != nil {
		// Anyone can send a bad cookie, but only the app writes to the store.
		if st.store != nil {
			slog.WarnContext(r.Context(), "session: a stored session can't be read, starting a new one", "id", id, "error", err)
		}
		return s, nil
	}
	created, seen := time.UnixMilli(p.Created), time.UnixMilli(p.Seen)
	if !core.Now(r.Context()).Before(st.expiry(created, seen)) {
		return s, nil
	}
	s.token, s.id, s.user, s.created, s.seen = c.Value, id, p.User, created, seen
	if st.store == nil {
		s.id = p.ID
	}
	maps.Copy(s.data, p.Data)
	for _, k := range p.Flash {
		s.old[k] = true
	}
	s.loaded, s.stored = true, true
	return s, nil
}

// checked returns the ctx of one WebSocket call. Such a call never loads or saves
// the session, so this is where logout, rotation and expiry reach an open
// connection. It runs before the call, never from a data function: there a store
// read could wait for a connection that the command's transaction holds. The
// session of the connection is left as it is, since its calls share it.
func (s *session) checked(ctx context.Context) context.Context {
	out, _, err := s.check(ctx)
	if err != nil && ctx.Err() == nil { // a client can cancel its calls at will
		slog.WarnContext(out, "session: checking a WebSocket session", "error", err)
	}
	return out
}

// check is checked, which also reports whether the session still holds. On an error the
// ctx has no session, so that a slog.Handler reading it finds none.
func (s *session) check(ctx context.Context) (context.Context, bool, error) {
	s.mu.Lock()
	snapshot := errors.Is(s.locked, ErrReadOnly) && s.loaded
	id, user, created, seen := s.id, s.user, s.created, s.seen
	s.mu.Unlock()
	if !snapshot {
		return ctx, true, nil
	}
	valid, err := s.st.valid(ctx, id, user, created, seen)
	switch {
	case err != nil:
		return context.WithValue(ctx, ctxKey{}, struct{}{}), false, fmt.Errorf("session %s: %w", id, err)
	case !valid:
		return context.WithValue(ctx, ctxKey{}, &session{st: s.st, locked: ErrReadOnly}), false, nil
	}
	return ctx, true, nil
}

// valid reports whether the session of a handshake still holds. The cookie driver
// has the data in the cookie, so expiry is all there is to check.
func (st *state) valid(ctx context.Context, id, user string, created, seen time.Time) (ok bool, err error) {
	// The command's recover does not cover this: a panicking store would end the process.
	defer func() {
		if p := recover(); p != nil {
			ok, err = false, fmt.Errorf("panic: %v", p)
		}
	}()
	if st.store != nil {
		readCtx, cancel := context.WithTimeout(context.WithValue(ctx, ctxKey{}, struct{}{}), readTimeout)
		defer cancel()
		raw, found, err := st.store.Read(readCtx, id)
		if err != nil || !found {
			return false, err
		}
		p, err := st.decode(id, raw)
		if err != nil || p.User != user {
			return false, nil // a session that can't be read is gone
		}
		created, seen = time.UnixMilli(p.Created), time.UnixMilli(p.Seen)
	}
	return core.Now(ctx).Before(st.expiry(created, seen)), nil
}

// expiry is when a session ends that started at created and was last seen at seen.
func (st *state) expiry(created, seen time.Time) time.Time {
	idle := seen.Add(st.cfg.Lifetime)
	if st.cfg.AbsoluteLifetime < 0 {
		return idle
	}
	if end := created.Add(st.cfg.AbsoluteLifetime); end.Before(idle) {
		return end
	}
	return idle
}

// additional ties a ciphertext to its place: another row, or a cookie of another
// name, does not decrypt it.
func (st *state) additional(id string) []byte {
	if st.store == nil {
		return []byte("cookie " + st.cfg.CookieName)
	}
	return []byte(id)
}

func (st *state) decode(id string, raw []byte) (payload, error) {
	var p payload
	if st.cipher != nil {
		var err error
		if raw, err = st.cipher.Open(raw, st.additional(id)); err != nil {
			return p, err
		}
	}
	err := channel.UnmarshalJSON(raw, &p)
	return p, err
}

// save stores s if needed and returns the cookie to send, if any. It runs once:
// afterwards s can be read but not changed.
func (st *state) save(ctx context.Context, s *session, r *http.Request) (*http.Cookie, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.locked = ErrCommitted
	if s.ignored {
		return nil, nil
	}
	if s.err != nil {
		return nil, s.err
	}
	data, flash := s.data, s.fresh
	switch {
	case len(s.old) == 0:
	case s.used:
		data = maps.Clone(data) // a stream may still read what ends here
		for k := range s.old {
			delete(data, k)
		}
		s.dirty = true
	default: // a request that ignored the session leaves the flash data to the next
		flash = s.old
	}
	if !s.stored && len(data) == 0 && s.user == "" && !s.login && !st.cfg.SaveUninitialized {
		// The request ended its session, or never had one. Unless it logged out, a
		// cookie that opened nothing is left alone: clearing it could undo a login of
		// another request.
		removed, err := st.retire(ctx, s)
		drop := removed && s.loaded
		if s.invalidated {
			drop = len(r.CookiesNamed(st.cfg.CookieName)) > 0
		}
		if err != nil || !drop {
			return nil, err
		}
		c := st.cfg.cookie("") //nolint:gosec // G124: the attributes are Config's, checked by validate
		c.MaxAge = -1
		return c, nil
	}
	now := core.Now(ctx)
	if s.stored && !s.dirty && now.Sub(s.seen) < st.cfg.Lifetime/20 {
		return nil, nil
	}
	if s.created.IsZero() {
		s.created = now
	}
	expires := st.expiry(s.created, now)
	p := payload{User: s.user, Created: s.created.UnixMilli(), Seen: now.UnixMilli(), Data: data, Flash: slices.Sorted(maps.Keys(flash))}
	if st.store == nil {
		p.ID = s.id
	}
	raw, err := channel.MarshalJSON(p)
	if err != nil {
		return nil, err
	}
	if st.cipher != nil {
		if raw, err = st.cipher.Seal(raw, st.additional(s.id)); err != nil {
			return nil, err
		}
	}
	token := s.token
	if st.store == nil {
		token = base64.RawURLEncoding.EncodeToString(raw)
		if len(st.cfg.CookieName)+len(token) > maxCookie {
			return nil, ErrCookieTooLarge
		}
	} else {
		rec := Record{
			Payload: raw, UserID: s.user, IP: clientIP(r), UserAgent: userAgent(r),
			CreatedAt: s.created.UTC(), LastActivity: now.UTC(), ExpiresAt: expires.UTC(),
		}
		if s.stored {
			// Not there: another request ended or renewed the session meanwhile, and
			// its cookie is the one that counts.
			if ok, err := st.store.Update(ctx, s.id, rec); err != nil || !ok {
				return nil, err
			}
		} else {
			// Claim the old ID before publishing a replacement. A rotation loses to a
			// logout or rotation that removed the ID first, a login or logout does
			// not. A failed Create leaves the old ID revoked, even on stores without
			// multi-key transactions.
			if removed, err := st.retire(ctx, s); err != nil || !removed && !s.login && !s.invalidated {
				return nil, err
			}
			if err := st.store.Create(ctx, s.id, rec); err != nil {
				return nil, err
			}
		}
	}
	c := st.cfg.cookie(token) //nolint:gosec // G124: the attributes are Config's, checked by validate
	if !st.cfg.ExpireOnClose {
		c.MaxAge = max(1, int(expires.Sub(now)/time.Second))
	}
	return c, nil
}

// retire ends the session s replaces: its record and its WebSocket connections.
func (st *state) retire(ctx context.Context, s *session) (bool, error) {
	if s.drop == "" {
		return true, nil
	}
	if st.store != nil {
		if removed, err := st.store.Delete(ctx, s.drop); err != nil || !removed {
			return removed, err
		}
	}
	closeConnections(ctx, channel.SessionConnections(s.drop))
	return true, nil
}

// destroyOthers does what DestroyOtherSessions asked for, if it was called.
func (st *state) destroyOthers(ctx context.Context, s *session) error {
	s.mu.Lock()
	user, id := s.othersOf, s.id
	s.mu.Unlock()
	if user == "" {
		return nil
	}
	return st.destroyUser(ctx, user, id)
}

// destroyUser ends the sessions of user except the one with the ID except, and closes the
// connections of all of them.
func (st *state) destroyUser(ctx context.Context, user, except string) error {
	if store, ok := st.store.(UserSessions); ok {
		if err := store.DestroyOthers(ctx, user, except); err != nil {
			return err
		}
	}
	closeConnections(ctx, channel.UserConnections(user))
	return nil
}

// closeConnections closes the WebSocket connections with key. Call it after the store
// deleted their sessions: a client reconnects at once, and must not find its own.
func closeConnections(ctx context.Context, key string) {
	v, _ := core.AppValue(ctx, channel.CloseConnectionsKey{})
	if closeKey, ok := v.(func(context.Context, string) error); ok {
		if err := closeKey(ctx, key); err != nil {
			slog.ErrorContext(ctx, "session: closing WebSocket connections", "error", err)
		}
	}
}

func clientIP(r *http.Request) string {
	if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		return host
	}
	return r.RemoteAddr
}

func userAgent(r *http.Request) string {
	ua := r.UserAgent()
	return strings.ToValidUTF8(ua[:min(len(ua), maxUserAgent)], "")
}

// writer saves the session right before the response headers are sent.
type writer struct {
	http.ResponseWriter
	r      *http.Request
	st     *state
	s      *session
	done   bool // the headers are sent, or the connection is hijacked
	failed bool // the save failed: the problem replaced the handler's response
}

// Unwrap gives http.ResponseController the methods writer does not have.
func (w *writer) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// save saves the session and reports whether the handler's response may go on.
func (w *writer) save() bool {
	w.done = true
	ctx, cancel := context.WithTimeout(context.WithoutCancel(w.r.Context()), saveTimeout)
	defer cancel()
	c, err := w.st.save(ctx, w.s, w.r)
	if err == nil {
		err = w.st.destroyOthers(ctx, w.s)
	}
	h := w.Header()
	if err != nil {
		core.ReportFailure(channel.Key{}, ctx, "session: save", err)
		w.failed = true
		for _, k := range []string{"Cache-Control", "Content-Disposition", "Content-Encoding", "Content-Length", "Etag", "Last-Modified", "Location", "Set-Cookie"} {
			h.Del(k)
		}
		writeProblem(w.ResponseWriter, w.r, http.StatusInternalServerError, internalProblem)
		return false
	}
	if c != nil {
		http.SetCookie(w.ResponseWriter, c)
		h.Add("Cache-Control", `no-cache="Set-Cookie"`)
	}
	if c != nil || w.s.varies.Load() || w.s.wasUsed() {
		h.Add("Vary", "Cookie")
	}
	return true
}

func (s *session) wasUsed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.used
}

// WriteHeader implements http.ResponseWriter.
func (w *writer) WriteHeader(status int) {
	informational := status < 200 && status != http.StatusSwitchingProtocols
	if w.failed || !informational && !w.done && !w.save() {
		return
	}
	w.ResponseWriter.WriteHeader(status)
}

// Write implements http.ResponseWriter.
func (w *writer) Write(b []byte) (int, error) {
	if !w.done {
		w.WriteHeader(http.StatusOK)
	}
	if w.failed {
		return len(b), nil
	}
	return w.ResponseWriter.Write(b)
}

// FlushError is the Flush of http.ResponseController: it sends the headers too.
func (w *writer) FlushError() error {
	if !w.done {
		w.WriteHeader(http.StatusOK)
	}
	return http.NewResponseController(w.ResponseWriter).Flush()
}

// Flush implements http.Flusher, for handlers that assert it.
func (w *writer) Flush() { _ = w.FlushError() }

// Hijack implements http.Hijacker. The handler now writes the response itself, as a
// WebSocket handshake does, so no cookie can follow: the session becomes read-only.
func (w *writer) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	conn, rw, err := http.NewResponseController(w.ResponseWriter).Hijack()
	if err != nil {
		return nil, nil, err
	}
	if !w.done {
		w.done = true
		w.s.mu.Lock()
		defer w.s.mu.Unlock()
		w.s.locked = ErrReadOnly
		if w.s.dirty {
			slog.ErrorContext(w.r.Context(), "session: changes made before a connection upgrade are lost", "error", ErrReadOnly)
		}
	}
	return conn, rw, nil
}

const (
	internalProblem    = `{"title":"Internal Server Error","status":500,"code":"internal","detail":"internal error"}` + "\n"
	crossOriginProblem = `{"title":"Forbidden","status":403,"code":"forbidden","detail":"cross-origin request refused"}` + "\n"
)

func writeProblem(w http.ResponseWriter, r *http.Request, status int, problem string) {
	w.Header().Set("Content-Type", "application/problem+json")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	if r.Method != http.MethodHead {
		_, _ = io.WriteString(w, problem)
	}
}
