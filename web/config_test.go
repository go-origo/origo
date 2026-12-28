package web

import (
	"context"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/go-origo/origo/core"

	"github.com/go-origo/origo/internal/boot"
)

// What net/http reports, such as a panic in a middleware, reaches slog as a warning.
func TestServerErrorsAreWarnings(t *testing.T) {
	defer slog.SetDefault(slog.Default())
	var out strings.Builder
	slog.SetDefault(slog.New(slog.NewTextHandler(&out, &slog.HandlerOptions{Level: slog.LevelWarn})))
	(&Server{}).httpServer(t.Context()).ErrorLog.Print("http: panic serving")
	if !strings.Contains(out.String(), `level=WARN msg="http: panic serving"`) {
		t.Errorf("log = %q", out.String())
	}
}

func TestConfigValidation(t *testing.T) {
	type effective struct {
		readHeader, read, write, idle, shutdown time.Duration
		body                                    int64
		headerBytes                             int
	}
	defaults := effective{readHeader: 5 * time.Second, read: 30 * time.Second, idle: 60 * time.Second,
		shutdown: 10 * time.Second, body: 1 << 20}
	for name, tc := range map[string]struct {
		cfg  Config
		want effective
		errs []string
	}{
		"zero": {want: defaults},
		"positive": {
			cfg: Config{MaxBodyBytes: 10, ReadHeaderTimeout: time.Second, ReadTimeout: 2 * time.Second,
				WriteTimeout: 3 * time.Second, IdleTimeout: 4 * time.Second, MaxHeaderBytes: 5, ShutdownTimeout: 6 * time.Second},
			want: effective{readHeader: time.Second, read: 2 * time.Second, write: 3 * time.Second,
				idle: 4 * time.Second, shutdown: 6 * time.Second, body: 10, headerBytes: 5},
		},
		"sentinel": {
			cfg:  Config{ReadTimeout: NoTimeout, WriteTimeout: NoTimeout, IdleTimeout: NoTimeout},
			want: effective{readHeader: 5 * time.Second, shutdown: 10 * time.Second, body: 1 << 20},
		},
		"negative": {
			cfg: Config{MaxBodyBytes: -1, ReadHeaderTimeout: NoTimeout, ReadTimeout: -2, WriteTimeout: -2,
				IdleTimeout: -time.Second, MaxHeaderBytes: -1, ShutdownTimeout: NoTimeout},
			errs: []string{
				"web: MaxBodyBytes must be nonnegative",
				"web: MaxHeaderBytes must be nonnegative",
				"web: ReadHeaderTimeout must be nonnegative",
				"web: ReadTimeout must be nonnegative or web.NoTimeout",
				"web: WriteTimeout must be nonnegative or web.NoTimeout",
				"web: IdleTimeout must be nonnegative or web.NoTimeout",
				"web: ShutdownTimeout must be nonnegative",
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := New(tc.cfg)
			err := boot.New(core.App{}, s).Build()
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
			srv := s.httpServer(context.Background())
			got := effective{readHeader: srv.ReadHeaderTimeout, read: srv.ReadTimeout, write: srv.WriteTimeout,
				idle: srv.IdleTimeout, shutdown: s.cfg.ShutdownTimeout, body: s.cfg.MaxBodyBytes, headerBytes: srv.MaxHeaderBytes}
			if got != tc.want {
				t.Errorf("effective config = %+v, want %+v", got, tc.want)
			}
		})
	}
}
