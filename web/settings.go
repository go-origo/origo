package web

import (
	"fmt"
	"net/http"
	"time"

	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/channel"
)

type (
	maxBodyKey      struct{}
	readTimeoutKey  struct{}
	writeTimeoutKey struct{}
	undocumentedKey struct{}
)

// MaxBody overrides Config.MaxBodyBytes for a command or a branch:
// HTTP("POST /imports", web.MaxBody(10<<20)). bytes must be positive. A raw
// Handler, which otherwise reads its body without limit, gets the body
// wrapped with http.MaxBytesReader.
func MaxBody(bytes int64) core.HTTPOption {
	return core.NewHTTPOption(channel.Key{}, maxBodyKey{}, bytes)
}

// ReadTimeout overrides Config.ReadTimeout for reading the request body of a
// command or a branch: HTTP("POST /imports", web.ReadTimeout(5*time.Minute)).
// NoTimeout removes the deadline. It is applied through http.ResponseController
// once the route matches, so headers stay under the server's timeouts, and it
// has no effect when Middleware wraps the ResponseWriter without an Unwrap method.
func ReadTimeout(d time.Duration) core.HTTPOption {
	return core.NewHTTPOption(channel.Key{}, readTimeoutKey{}, d)
}

// WriteTimeout overrides Config.WriteTimeout for writing the response of a
// command or a branch: HTTP("GET /export", web.WriteTimeout(30*time.Second)).
// NoTimeout removes the deadline. It has the same ResponseController caveat as
// ReadTimeout.
func WriteTimeout(d time.Duration) core.HTTPOption {
	return core.NewHTTPOption(channel.Key{}, writeTimeoutKey{}, d)
}

// Undocumented leaves a command or a branch out of the OpenAPI document:
// HTTP("/internal", web.Undocumented()). The route still serves requests.
func Undocumented() core.HTTPOption {
	return core.NewHTTPOption(channel.Key{}, undocumentedKey{}, true)
}

type settings struct {
	maxBody                   int64
	readTimeout, writeTimeout time.Duration
	undocumented              bool
}

func readSettings(cmd *core.Info) (settings, error) {
	var s settings
	var ok bool
	if s.maxBody, ok = channel.Setting[int64](cmd, maxBodyKey{}); ok && s.maxBody <= 0 {
		return s, fmt.Errorf("web.MaxBody must be positive, got %d", s.maxBody)
	}
	for _, t := range []struct {
		key  any
		name string
		dst  *time.Duration
	}{
		{readTimeoutKey{}, "web.ReadTimeout", &s.readTimeout},
		{writeTimeoutKey{}, "web.WriteTimeout", &s.writeTimeout},
	} {
		d, ok := channel.Setting[time.Duration](cmd, t.key)
		if ok && d <= 0 && d != NoTimeout {
			return s, fmt.Errorf("%s must be positive or web.NoTimeout, got %v", t.name, d)
		}
		*t.dst = d
	}
	s.undocumented, _ = channel.Setting[bool](cmd, undocumentedKey{})
	return s, nil
}

// applyDeadlines replaces the server-wide deadlines for this request. Errors
// mean the writer cannot set deadlines (http.ErrNotSupported), and the
// server's timeouts then stay in force.
func (e *endpoint) applyDeadlines(w http.ResponseWriter) {
	if e.readTimeout == 0 && e.writeTimeout == 0 {
		return
	}
	rc := http.NewResponseController(w)
	if e.readTimeout != 0 {
		_ = rc.SetReadDeadline(deadline(e.readTimeout))
	}
	if e.writeTimeout != 0 {
		_ = rc.SetWriteDeadline(deadline(e.writeTimeout))
	}
}

func deadline(d time.Duration) time.Time {
	if d == NoTimeout {
		return time.Time{}
	}
	return time.Now().Add(d)
}
