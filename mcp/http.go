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

// clientKey is what MaxSessionsPerClient counts by.
func clientKey(remoteAddr string) string {
	if addr := channel.ParseRemoteAddr(remoteAddr); addr.IsValid() {
		return channel.ClientNetwork(addr).String()
	}
	return remoteAddr
}

func (s *Server) post(w http.ResponseWriter, r *http.Request) {
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	_, subtype, _ := strings.Cut(mediaType, "/")
	if err != nil || mediaType != "application/json" && (len(subtype) <= len("+json") || !strings.HasSuffix(subtype, "+json")) {
		http.Error(w, "a JSON Content-Type is required", http.StatusUnsupportedMediaType)
		return
	}
	version := r.Header.Get(versionHeader)
	stateless := version != "" && isStateless("", version)
	sid := r.Header.Get(sessionHeader)
	if !stateless && sid != "" && !s.hasSession(sid) {
		http.Error(w, "unknown session", http.StatusNotFound)
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(channel.ServerWriter(w), r.Body, maxBody))
	if err != nil {
		if _, tooBig := errors.AsType[*http.MaxBytesError](err); tooBig {
			http.Error(w, "the body is too large", http.StatusRequestEntityTooLarge)
		} else {
			http.Error(w, "the body can't be read", http.StatusBadRequest)
		}
		return
	}
	ctx := context.WithValue(r.Context(), channel.RemoteAddrKey{}, r.RemoteAddr)
	trimmed := bytes.TrimSpace(body)
	if rerr := checkVersion(r.Header); rerr != nil {
		req, kind, _ := decodeMessage(trimmed)
		if kind != msgRequest {
			req.ID = nil
		}
		writeError(w, req.ID, rerr)
		return
	}
	if !stateless && len(trimmed) > 0 && trimmed[0] == '[' {
		resp := s.handleBatch(ctx, trimmed, r.Header.Values, sid != "")
		if resp == nil {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		writeJSON(w, http.StatusOK, resp)
		return
	}
	req, kind, rerr := decodeMessage(trimmed)
	if stateless && kind == msgResponse {
		req.ID, rerr = nil, errInvalidRequest // a client answers with a new request instead
	}
	if rerr != nil {
		if stateless {
			writeError(w, req.ID, rerr)
		} else {
			writeJSON(w, http.StatusOK, encode(req.ID, nil, rerr))
		}
		return
	}
	if kind != msgRequest {
		w.WriteHeader(http.StatusAccepted)
		return
	}
	if rerr := checkHeaders(r.Header, req); rerr != nil {
		writeError(w, req.ID, rerr)
		return
	}
	if stateless || req.stateless() {
		resp, rerr := s.replyStateless(ctx, req, r.Header.Values)
		writeJSON(w, errorStatus(rerr), resp)
		return
	}
	resp, initialized := s.reply(ctx, req, r.Header.Values, sid != "")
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
	writeJSON(w, http.StatusOK, resp)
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

func writeJSON(w http.ResponseWriter, status int, b []byte) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(b) //nolint:gosec // G705: JSON with its Content-Type, not HTML
}
