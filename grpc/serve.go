package grpc

import (
	"context"
	"errors"
	"net"
	"time"

	"google.golang.org/grpc"
	_ "google.golang.org/grpc/encoding/gzip" // Register gzip for incoming and outgoing messages.

	"github.com/go-origo/origo/internal/channel"
)

// Serve listens until the app shuts down or the listener fails.
func (s *Server) Serve(_ channel.Key, ctx context.Context) error {
	if s.server == nil {
		return errors.New("grpc: Build must succeed before Serve")
	}
	var lc net.ListenConfig
	listener, err := lc.Listen(ctx, "tcp", s.cfg.Addr)
	if err != nil {
		return err
	}
	return s.ServeListener(ctx, listener)
}

// ErrShutdownTimeout indicates that graceful shutdown expired and the server was stopped.
var ErrShutdownTimeout = errors.New("grpc: shutdown timed out")

// ServeListener serves a built channel on listener until shutdown or a listener error.
func (s *Server) ServeListener(ctx context.Context, listener net.Listener) error {
	if s.server == nil {
		return errors.New("grpc: Build must succeed before ServeListener")
	}
	exited := make(chan struct{})
	drained := make(chan struct{})
	timedOut := false
	go func() {
		defer close(drained)
		select {
		case <-exited:
			if s.health != nil {
				s.health.Shutdown()
			}
			return
		case <-ctx.Done():
		}
		s.stop()
		if s.health != nil {
			s.health.Shutdown()
		}
		done := make(chan struct{})
		go func() {
			s.server.GracefulStop()
			close(done)
		}()
		timer := time.NewTimer(s.cfg.ShutdownTimeout)
		defer timer.Stop()
		select {
		case <-done:
		case <-timer.C:
			timedOut = true
			s.server.Stop()
		}
	}()
	err := s.server.Serve(listener)
	close(exited)
	<-drained
	if timedOut {
		return ErrShutdownTimeout
	}
	if errors.Is(err, grpc.ErrServerStopped) && ctx.Err() != nil {
		return nil //nolint:nilerr // graceful stop after context cancellation is expected
	}
	return err
}
