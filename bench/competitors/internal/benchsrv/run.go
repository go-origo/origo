package benchsrv

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"time"
)

// Flags holds CLI flags shared across every benchmark server binary.
type Flags struct {
	Addr        string
	MetricsAddr string
	Quiet       bool
}

// ParseFlags parses -addr, -metrics-addr, and -quiet and silences slog when quiet.
func ParseFlags() Flags {
	var flags Flags
	flag.StringVar(&flags.Addr, "addr", "127.0.0.1:0", "HTTP listen address")
	flag.StringVar(&flags.MetricsAddr, "metrics-addr", "", "optional separate metrics listen address")
	flag.BoolVar(&flags.Quiet, "quiet", true, "discard default slog output")
	flag.Parse()

	if flags.Quiet {
		slog.SetDefault(slog.New(slog.DiscardHandler))
	}
	return flags
}

// ServeHTTP binds flags.Addr (and optional metrics), prints bound addresses to
// stdout, and serves handler until ctx is canceled.
func ServeHTTP(ctx context.Context, flags Flags, handler http.Handler) error {
	var boundMetrics string
	if flags.MetricsAddr != "" {
		metricsSrv, metricsLn, err := ListenMetrics(flags.MetricsAddr)
		if err != nil {
			return err
		}
		defer func() { _ = metricsSrv.Close() }()
		boundMetrics = metricsLn.Addr().String()
	}

	listener, err := net.Listen("tcp", flags.Addr)
	if err != nil {
		return err
	}
	defer func() { _ = listener.Close() }()

	_, _ = fmt.Println(listener.Addr().String())
	if boundMetrics != "" {
		_, _ = fmt.Println(boundMetrics)
	}

	server := &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: time.Second,
	}
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = server.Shutdown(shutdownCtx)
	}()

	err = server.Serve(listener)
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}
