package mcp

import (
	"bytes"
	"crypto/rand"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
)

func (s *Server) httpHandler() http.Handler { return http.HandlerFunc(s.serveHTTP) }

func (s *Server) serveHTTP(w http.ResponseWriter, r *http.Request) {
	if !s.originAllowed(r) {
		http.Error(w, "origin not allowed", http.StatusForbidden)
		return
	}
	switch r.Method {
	case http.MethodPost:
		s.post(w, r)
	case http.MethodDelete:
		s.closeSession(w, r)
	default:
		w.Header().Set("Allow", "POST, DELETE")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// originAllowed protects against DNS rebinding: a browser always sends Origin, other clients
// usually don't.
func (s *Server) originAllowed(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true
	}
	u, err := url.Parse(origin)
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/") || (u.Scheme != "http" && u.Scheme != "https") {
		return false
	}
	if strings.EqualFold(u.Host, r.Host) || loopbackHost(u.Hostname()) && loopbackHost((&url.URL{Host: r.Host}).Hostname()) {
		return true
	}
	return slices.ContainsFunc(s.cfg.AllowedOrigins, func(a string) bool {
		return strings.EqualFold(strings.TrimRight(a, "/"), strings.TrimRight(origin, "/"))
	})
}

func loopbackHost(host string) bool {
	switch strings.ToLower(host) {
	case "localhost", "127.0.0.1", "::1":
		return true
	}
	return false
}

func (s *Server) evictExpiredLocked(now time.Time) {
	for elem := s.order.Back(); elem != nil; {
		prev := elem.Prev()
		sess := elem.Value.(*session)
		if now.Sub(sess.lastUsed) < s.cfg.SessionTTL {
			break
		}
		delete(s.sessions, sess.id)
		s.order.Remove(elem)
		elem = prev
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
		delete(s.sessions, id)
		s.order.Remove(elem)
		s.evictExpiredLocked(now)
		return false
	}
	sess.lastUsed = now
	s.order.MoveToFront(elem)
	return true
}

func (s *Server) issueSession(w http.ResponseWriter) {
	id := rand.Text()
	s.mu.Lock()
	now := s.now()
	s.evictExpiredLocked(now)
	for s.order.Len() >= s.maxSessions {
		tail := s.order.Back()
		if tail == nil {
			break
		}
		delete(s.sessions, tail.Value.(*session).id)
		s.order.Remove(tail)
	}
	s.sessions[id] = s.order.PushFront(&session{id: id, lastUsed: now})
	s.mu.Unlock()
	w.Header().Set(sessionHeader, id)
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
		s.issueSession(w)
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
		delete(s.sessions, sid)
		s.order.Remove(elem)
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
