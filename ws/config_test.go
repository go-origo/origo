package ws

import (
	"strings"
	"testing"
	"time"

	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/channel"
)

func TestConfigValidation(t *testing.T) {
	for name, tc := range map[string]struct {
		cfg  Config
		want Config
		errs []string
	}{
		"zero": {want: Config{MaxMessageBytes: 1 << 20, MaxInFlight: 16, IdleTimeout: 60 * time.Second, WriteTimeout: 10 * time.Second}},
		"positive": {
			cfg:  Config{MaxMessageBytes: 10, MaxInFlight: 2, IdleTimeout: time.Second, WriteTimeout: 2 * time.Second},
			want: Config{MaxMessageBytes: 10, MaxInFlight: 2, IdleTimeout: time.Second, WriteTimeout: 2 * time.Second},
		},
		"sentinel": {
			cfg:  Config{IdleTimeout: NoTimeout, WriteTimeout: NoTimeout},
			want: Config{MaxMessageBytes: 1 << 20, MaxInFlight: 16, IdleTimeout: NoTimeout, WriteTimeout: NoTimeout},
		},
		"negative": {
			cfg: Config{MaxMessageBytes: -1, MaxInFlight: -1, IdleTimeout: -2, WriteTimeout: -time.Second},
			errs: []string{
				"ws: MaxMessageBytes must be nonnegative",
				"ws: MaxInFlight must be nonnegative",
				"ws: IdleTimeout must be nonnegative or ws.NoTimeout",
				"ws: WriteTimeout must be nonnegative or ws.NoTimeout",
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := New(tc.cfg)
			err := core.New(channel.Key{}, core.App{}, s).Build()
			if len(tc.errs) > 0 {
				if err == nil {
					t.Fatal("Build passed with invalid config")
				}
				for _, want := range tc.errs {
					if !strings.Contains(err.Error(), want) {
						t.Errorf("Build error %q lacks %q", err, want)
					}
				}
				return
			}
			if err != nil {
				t.Fatalf("Build() = %v", err)
			}
			got := Config{MaxMessageBytes: s.cfg.MaxMessageBytes, MaxInFlight: s.cfg.MaxInFlight,
				IdleTimeout: s.cfg.IdleTimeout, WriteTimeout: s.cfg.WriteTimeout}
			if got.MaxMessageBytes != tc.want.MaxMessageBytes || got.MaxInFlight != tc.want.MaxInFlight ||
				got.IdleTimeout != tc.want.IdleTimeout || got.WriteTimeout != tc.want.WriteTimeout {
				t.Errorf("config = %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestNoTimeoutServes(t *testing.T) {
	srv := newTestServer(t, Config{IdleTimeout: NoTimeout, WriteTimeout: NoTimeout})
	c := dial(t, srv, nil)
	got := c.call(t, `{"id":1,"method":"echo","input":{"text":"hi"}}`)
	if out, _ := got["output"].(map[string]any); out["text"] != "hi" {
		t.Fatalf("reply = %v", got)
	}
}
