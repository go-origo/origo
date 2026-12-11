package web

import (
	"fmt"
	"net/http"
	"time"

	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/channel"
)

type (
	// MaxBodyKey is the type of MaxBody.
	MaxBodyKey struct{}
	// ReadTimeoutKey is the type of ReadTimeout.
	ReadTimeoutKey struct{}
	// WriteTimeoutKey is the type of WriteTimeout.
	WriteTimeoutKey struct{}
	// UndocumentedKey is the type of Undocumented.
	UndocumentedKey struct{}
)

var (
	// MaxBody overrides Config.MaxBodyBytes for a command or a branch:
	// Set(web.MaxBody, 10<<20). The value is a positive byte count. A raw
	// Handler, which otherwise reads its body without limit, gets the body
	// wrapped with http.MaxBytesReader.
	MaxBody = MaxBodyKey{}

	// ReadTimeout overrides Config.ReadTimeout for reading the request body of a
	// command or a branch: Set(web.ReadTimeout, 5*time.Minute). NoTimeout removes
	// the deadline. It is applied through http.ResponseController once the route
	// matches, so headers stay under the server's timeouts, and it has no effect
	// when Middleware wraps the ResponseWriter without an Unwrap method.
	ReadTimeout = ReadTimeoutKey{}

	// WriteTimeout overrides Config.WriteTimeout for writing the response of a
	// command or a branch: Set(web.WriteTimeout, 30*time.Second). NoTimeout
	// removes the deadline. It has the same ResponseController caveat as
	// ReadTimeout.
	WriteTimeout = WriteTimeoutKey{}

	// Undocumented leaves a command or a branch out of the OpenAPI document:
	// Set(web.Undocumented, true). The route still serves requests.
	Undocumented = UndocumentedKey{}
)

type settings struct {
	maxBody                   int64
	readTimeout, writeTimeout time.Duration
	undocumented              bool
}

func readSettings(cmd *core.Info) (settings, error) {
	var s settings
	var err error
	if s.maxBody, _, err = channel.Setting[int64](cmd, MaxBody, "web.MaxBody"); err != nil {
		return s, err
	}
	if s.maxBody < 0 || s.maxBody == 0 && isSet(cmd, MaxBody) {
		return s, fmt.Errorf("web.MaxBody must be positive, got %d", s.maxBody)
	}
	for _, t := range []struct {
		key  any
		name string
		dst  *time.Duration
	}{
		{ReadTimeout, "web.ReadTimeout", &s.readTimeout},
		{WriteTimeout, "web.WriteTimeout", &s.writeTimeout},
	} {
		d, ok, err := channel.Setting[time.Duration](cmd, t.key, t.name)
		if err != nil {
			return s, err
		}
		if ok && d <= 0 && d != NoTimeout {
			return s, fmt.Errorf("%s must be positive or web.NoTimeout, got %v", t.name, d)
		}
		*t.dst = d
	}
	s.undocumented, _, err = channel.Setting[bool](cmd, Undocumented, "web.Undocumented")
	return s, err
}

func isSet(cmd *core.Info, key any) bool {
	_, ok := cmd.Value(key)
	return ok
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
