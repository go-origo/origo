package mcp

import (
	"strings"
	"testing"
	"time"

	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/channel"
)

func TestSessionTTLValidation(t *testing.T) {
	for name, tc := range map[string]struct {
		ttl, want time.Duration
		err       string
	}{
		"zero":     {want: defaultSessionTTL},
		"positive": {ttl: time.Minute, want: time.Minute},
		"negative": {ttl: -1, err: "mcp: SessionTTL must be nonnegative"},
	} {
		t.Run(name, func(t *testing.T) {
			s := New(Config{SessionTTL: tc.ttl})
			err := core.New(channel.Key{}, core.App{}, s).Build()
			if tc.err != "" {
				if err == nil || !strings.Contains(err.Error(), tc.err) {
					t.Fatalf("Build() = %v, want %q", err, tc.err)
				}
				return
			}
			if err != nil {
				t.Fatalf("Build() = %v", err)
			}
			if s.cfg.SessionTTL != tc.want {
				t.Errorf("SessionTTL = %v, want %v", s.cfg.SessionTTL, tc.want)
			}
		})
	}
}
