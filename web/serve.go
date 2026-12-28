package web

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"time"
	"unsafe"

	"github.com/go-origo/origo/internal/channel"
	"github.com/go-origo/origo/internal/term"
)

// ErrShutdownTimeout is returned by Serve when handlers are still running after
// the shutdown grace period, even after their request contexts were canceled.
var ErrShutdownTimeout = errors.New("web: shutdown timed out with requests still in flight")

// track counts running requests, middleware included, so Serve can tell what is left.
func (s *Server) track(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		idx := (uintptr(unsafe.Pointer(r)) >> 6) & 63 //nolint:gosec // G103: hashes request pointer to shard in-flight counters without allocation
		s.inFlight[idx].v.Add(1)
		defer s.inFlight[idx].v.Add(-1)
		next.ServeHTTP(w, r)
	})
}

// inApp gives the requests of h the app's modules and clock. Serve already put
// them in its base context; this covers Handler, mounted on another server.
func (s *Server) inApp(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if ctx := s.appContext(r.Context()); ctx != r.Context() {
			outer := r
			r = r.WithContext(ctx)
			// The router sets Pattern, for the caller to log; net/http removes the
			// temporary files of MultipartForm only from the request it made.
			defer func() { outer.Pattern, outer.MultipartForm = r.Pattern, r.MultipartForm }()
		}
		h.ServeHTTP(w, r)
	})
}

func (s *Server) inFlightCount() int64 {
	var total int64
	for i := range s.inFlight {
		total += s.inFlight[i].v.Load()
	}
	return total
}

// Serve runs until ctx ends. Then it takes no new requests, tells mounted channels that hold
// connections (such as ws) to drain, and waits for the running ones; the ones left after
// ShutdownTimeout see their context canceled.
func (s *Server) Serve(_ channel.Key, ctx context.Context) error {
	if s.handler == nil {
		return errors.New("web: Serve before Build")
	}
	ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", s.cfg.Addr)
	if err != nil {
		return err
	}
	boundAddr := ln.Addr().String()
	if s.cfg.OnReady != nil {
		s.cfg.OnReady(boundAddr)
	}
	if !s.cfg.DisableStartupMessage {
		out := s.cfg.StartupOutput
		if out == nil {
			out = os.Stderr
		}
		_, _ = io.WriteString(out, s.startupBanner(boundAddr, term.ColorEnabled(out)))
	}
	reqCtx, cancelReqs := context.WithCancel(s.appContext(context.WithoutCancel(ctx))) // keeps ctx values, such as a logger
	defer cancelReqs()
	srv := s.httpServer(reqCtx)
	failed := make(chan error, 1)
	go func() {
		if s.cfg.DisableStartupMessage {
			slog.Info("listening", "addr", boundAddr)
		}
		failed <- srv.Serve(ln)
	}()
	select {
	case err := <-failed:
		return err
	case <-ctx.Done():
	}
	grace, cancel := context.WithTimeout(context.WithoutCancel(ctx), s.cfg.ShutdownTimeout)
	defer cancel()
	for _, d := range s.drainers {
		d.DrainHTTP(channel.Key{})
	}
	shutdownErr := srv.Shutdown(grace)
	// Shutdown doesn't wait for hijacked connections; their handlers get the rest of the grace period.
	for shutdownErr == nil && s.inFlightCount() > 0 && grace.Err() == nil {
		time.Sleep(5 * time.Millisecond)
	}
	cancelReqs() // handlers that outlived the grace period learn it
	if shutdownErr != nil {
		_ = srv.Close()
	}
	// Poll the counter because a WaitGroup would race with requests starting on open connections.
	deadline := time.Now().Add(min(s.cfg.ShutdownTimeout/2, 2*time.Second))
	for s.inFlightCount() > 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if n := s.inFlightCount(); n > 0 {
		return fmt.Errorf("%w: %d remaining", ErrShutdownTimeout, n)
	}
	return nil
}

// httpServer maps NoTimeout to net/http's 0, which means no limit; Attach rejected every other negative.
func (s *Server) httpServer(reqCtx context.Context) *http.Server {
	return &http.Server{
		Handler:           s.handler,
		ReadHeaderTimeout: s.cfg.ReadHeaderTimeout,
		ReadTimeout:       max(s.cfg.ReadTimeout, 0),
		WriteTimeout:      max(s.cfg.WriteTimeout, 0),
		IdleTimeout:       max(s.cfg.IdleTimeout, 0),
		MaxHeaderBytes:    s.cfg.MaxHeaderBytes,
		BaseContext:       func(net.Listener) context.Context { return reqCtx },
		// Without it, a panic in a middleware would reach slog through the log
		// package, which has only the level info.
		ErrorLog: slog.NewLogLogger(slog.Default().Handler(), slog.LevelWarn),
	}
}
