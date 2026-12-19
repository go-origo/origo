package mcp

import (
	"bytes"
	"container/list"
	"context"
	"crypto/rand"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/netip"
	"strings"
	"time"

	"github.com/go-origo/origo/internal/channel"
)

func (s *Server) httpHandler() http.Handler { return http.HandlerFunc(s.serveHTTP) }

func (s *Server) serveHTTP(w http.ResponseWriter, r *http.Request) {
	if !channel.BrowserRequestAllowed(r, s.cfg.AllowedHosts, s.cfg.AllowedOrigins) {
		http.Error(w, "host or origin not allowed", http.StatusForbidden)
		return
	}
	switch r.Method {
	case http.MethodPost:
		// A standalone MCP handler can also be mounted inside another HTTP app.
		ctx := context.WithValue(r.Context(), channel.BrowserSessionKey{}, struct{}{})
		s.post(w, r.WithContext(ctx))
	case http.MethodDelete:
		s.closeSession(w, r)
	default:
		w.Header().Set("Allow", "POST, DELETE")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (s *Server) evictExpiredLocked(now time.Time) {
	for elem := s.order.Back(); elem != nil; {
		prev := elem.Prev()
		if now.Sub(elem.Value.(*session).lastUsed) < s.cfg.SessionTTL {
			break
		}
		s.removeLocked(elem)
		elem = prev
	}
}

func (s *Server) removeLocked(elem *list.Element) {
	sess := elem.Value.(*session)
	delete(s.sessions, sess.id)
	s.order.Remove(elem)
	s.perClient[sess.client]--
	if s.perClient[sess.client] == 0 {
		delete(s.perClient, sess.client)
	}
}

func (s *Server) hasSession(id string) bool {
	s.mu.Lock()
	now := s.now()
	defer s.mu.Unlock()
	elem, ok := s.sessions[id]
	if !ok {
		return false
	}
	sess := elem.Value.(*session)
	if now.Sub(sess.lastUsed) >= s.cfg.SessionTTL {
		s.removeLocked(elem)
		s.evictExpiredLocked(now)
		return false
	}
	sess.lastUsed = now
	s.order.MoveToFront(elem)
	return true
}

// issueSession adds a session and sets its header, or returns the HTTP status
// that refuses it. initialize needs no authentication, so a full table rejects
// the newcomer: dropping a live session would let anyone log the others out.
func (s *Server) issueSession(w http.ResponseWriter, r *http.Request) (refused int) {
	id, client := rand.Text(), clientKey(r.RemoteAddr)
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	s.evictExpiredLocked(now)
	switch {
	case s.perClient[client] >= s.cfg.MaxSessionsPerClient:
		return http.StatusTooManyRequests
	case s.order.Len() >= s.cfg.MaxSessions:
		return http.StatusServiceUnavailable
	}
	s.sessions[id] = s.order.PushFront(&session{id: id, client: client, lastUsed: now})
	s.perClient[client]++
	w.Header().Set(sessionHeader, id)
	return 0
}

// clientKey groups the addresses one client can use at will: the ports of an
// IPv4 address, or a whole IPv6 /64.
func clientKey(remoteAddr string) string {
	ap, err := netip.ParseAddrPort(remoteAddr)
	addr := ap.Addr()
	if err != nil {
		if addr, err = netip.ParseAddr(remoteAddr); err != nil { // RealIP sets no port
			return remoteAddr
		}
	}
	if addr = addr.Unmap(); addr.Is6() {
		p, _ := addr.WithZone("").Prefix(64)
		return p.String()
	}
	return addr.String()
}

func (s *Server) post(w http.ResponseWriter, r *http.Request) {
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	_, subtype, _ := strings.Cut(mediaType, "/")
	if err != nil || mediaType != "application/json" && (len(subtype) <= len("+json") || !strings.HasSuffix(subtype, "+json")) {
		http.Error(w, "a JSON Content-Type is required", http.StatusUnsupportedMediaType)
		return
	}
	sid := r.Header.Get(sessionHeader)
	if sid != "" && !s.hasSession(sid) {
		http.Error(w, "unknown session", http.StatusNotFound)
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	if err != nil {
		if _, tooBig := errors.AsType[*http.MaxBytesError](err); tooBig {
			http.Error(w, "the body is too large", http.StatusRequestEntityTooLarge)
		} else {
			http.Error(w, "the body can't be read", http.StatusBadRequest)
		}
		return
	}
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) > 0 && trimmed[0] == '[' {
		resp := s.handleBatch(r.Context(), trimmed, r.Header.Values, sid != "")
		if resp == nil {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		writeJSON(w, resp)
		return
	}
	req, kind, rerr := decodeMessage(trimmed)
	if rerr != nil {
		writeJSON(w, encode(req.ID, nil, rerr))
		return
	}
	if kind != msgRequest {
		w.WriteHeader(http.StatusAccepted)
		return
	}
	resp, initialized := s.reply(r.Context(), req, r.Header.Values, sid != "")
	if initialized {
		if status := s.issueSession(w, r); status != 0 {
			w.Header().Set("Retry-After", "60")
			http.Error(w, "too many sessions", status)
			return
		}
	}
	if resp == nil {
		w.WriteHeader(http.StatusAccepted)
		return
	}
	writeJSON(w, resp)
}

func (s *Server) closeSession(w http.ResponseWriter, r *http.Request) {
	sid := r.Header.Get(sessionHeader)
	if sid == "" {
		http.Error(w, sessionHeader+" is missing", http.StatusBadRequest)
		return
	}
	s.mu.Lock()
	now := s.now()
	elem, ok := s.sessions[sid]
	if ok {
		sess := elem.Value.(*session)
		s.removeLocked(elem)
		if now.Sub(sess.lastUsed) >= s.cfg.SessionTTL {
			ok = false
		}
	}
	s.mu.Unlock()
	if !ok {
		http.Error(w, "unknown session", http.StatusNotFound)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func writeJSON(w http.ResponseWriter, b []byte) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(b)
}
