package provider

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/go-origo/origo/sms"
)

func TestRetryAfter(t *testing.T) {
	const fullQueue, other = `40318`, `40300`
	date := func(d time.Duration) string { return time.Now().Add(d).UTC().Format(http.TimeFormat) }
	for name, tt := range map[string]struct {
		status       int
		code, header string
		min, max     time.Duration
	}{
		"seconds":         {429, other, "90", 90 * time.Second, 90 * time.Second},
		"date":            {429, other, date(time.Hour), 59 * time.Minute, time.Hour},
		"full queue":      {403, fullQueue, "90", 90 * time.Second, 90 * time.Second},
		"no header":       {429, other, "", time.Minute, time.Minute},
		"full, no header": {403, fullQueue, "", time.Minute, time.Minute},
		"now":             {429, other, "0", time.Minute, time.Minute},
		"past date":       {429, other, date(-time.Hour), time.Minute, time.Minute},
		"negative":        {429, other, "-5", time.Minute, time.Minute},
		"not a time":      {429, other, "soon", time.Minute, time.Minute},
		"too long":        {429, other, "9000000", 24 * time.Hour, 24 * time.Hour},
		"overflow":        {429, other, "99999999999999999999999", 24 * time.Hour, 24 * time.Hour},
		"distant date":    {429, other, date(1000 * time.Hour), 24 * time.Hour, 24 * time.Hour},
		"no rate limit":   {503, other, "90", 0, 0},
	} {
		t.Run(name, func(t *testing.T) {
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if tt.header != "" {
					w.Header().Set("Retry-After", tt.header)
				}
				w.WriteHeader(tt.status)
			}))
			defer s.Close()
			api := API{Name: "Test", QueueFullCodes: []string{fullQueue}, ErrorCode: func([]byte) string { return tt.code }}
			e, ok := errors.AsType[*sms.Error](api.Post(t.Context(), s.URL, http.Header{}, nil))
			if !ok || e.Permanent() {
				t.Fatalf("Post = %v, want an error to retry", e)
			}
			if got := e.RetryAfter(); got < tt.min || got > tt.max {
				t.Errorf("RetryAfter = %s, want %s to %s", got, tt.min, tt.max)
			}
		})
	}
}
