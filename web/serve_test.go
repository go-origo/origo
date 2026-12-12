package web

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-origo/origo/core"

	"github.com/go-origo/origo/internal/boot"
	"github.com/go-origo/origo/internal/channel"
)

type served struct {
	srv    *Server
	cancel context.CancelFunc
	done   chan error
	addr   string
}

func serve(t *testing.T, cfg Config, setup func(*API)) *served {
	t.Helper()
	ready := make(chan string, 1)
	cfg.Addr = "127.0.0.1:0"
	cfg.OnReady = func(addr string) { ready <- addr }
	_, srv := build(t, cfg, setup)
	ctx, cancel := context.WithCancel(context.Background())
	s := &served{srv: srv, cancel: cancel, done: make(chan error, 1)}
	go func() { s.done <- srv.Serve(channel.Key{}, ctx) }()
	select {
	case s.addr = <-ready:
	case <-time.After(5 * time.Second):
		t.Fatal("OnReady was not called")
	}
	t.Cleanup(cancel)
	return s
}

func (s *served) get(path string) (chan int, chan error) {
	status, failed := make(chan int, 1), make(chan error, 1)
	go func() {
		resp, err := http.Get("http://" + s.addr + path)
		if err != nil {
			failed <- err
			return
		}
		defer func() { _ = resp.Body.Close() }()
		_, _ = io.Copy(io.Discard, resp.Body)
		status <- resp.StatusCode
	}()
	return status, failed
}

func (s *served) wait(t *testing.T) error {
	t.Helper()
	select {
	case err := <-s.done:
		return err
	case <-time.After(10 * time.Second):
		t.Fatal("Serve did not return")
		return nil
	}
}

func TestServeDrains(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	s := serve(t, Config{}, func(app *API) {
		app.HTTP("GET /slow").Command(func(context.Context, core.NoInput) (string, core.NoErrors) {
			close(started)
			<-release
			return "done", nil
		})
	})
	status, failed := s.get("/slow")
	<-started
	s.cancel()
	// Shutdown closes the listener first: once a dial fails, /slow is still running and must drain.
	for {
		conn, err := net.Dial("tcp", s.addr)
		if err != nil {
			break
		}
		_ = conn.Close()
	}
	close(release)
	if err := s.wait(t); err != nil {
		t.Fatalf("Serve() = %v, want nil", err)
	}
	select {
	case code := <-status:
		if code != 200 {
			t.Errorf("status = %d", code)
		}
	case err := <-failed:
		t.Errorf("the running request failed: %v", err)
	}
	if _, err := http.Get("http://" + s.addr + "/slow"); err == nil {
		t.Errorf("the server still takes requests")
	}
}

func TestServeCancelsLingeringRequests(t *testing.T) {
	started := make(chan struct{})
	s := serve(t, Config{ShutdownTimeout: 100 * time.Millisecond}, func(app *API) {
		app.HTTP("GET /wait").Command(func(ctx context.Context, _ core.NoInput) (string, core.NoErrors) {
			close(started)
			<-ctx.Done()
			return "", nil
		})
	})
	_, _ = s.get("/wait")
	<-started
	s.cancel()
	if err := s.wait(t); err != nil {
		t.Fatalf("Serve() = %v, want nil: the handler sees its context end", err)
	}
}

func TestServeShutdownTimeout(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	s := serve(t, Config{ShutdownTimeout: 100 * time.Millisecond}, func(app *API) {
		app.HTTP("GET /stuck").Command(func(context.Context, core.NoInput) (string, core.NoErrors) {
			close(started)
			<-release
			return "", nil
		})
	})
	defer close(release)
	_, _ = s.get("/stuck")
	<-started
	s.cancel()
	err := s.wait(t)
	if !errors.Is(err, ErrShutdownTimeout) || !strings.Contains(err.Error(), "1 remaining") {
		t.Fatalf("Serve() = %v, want ErrShutdownTimeout with 1 remaining", err)
	}
}

func TestServeListenError(t *testing.T) {
	s := serve(t, Config{}, func(app *API) { app.HTTP("GET /ping").Command(ok) })
	defer s.cancel()
	_, srv := build(t, Config{Addr: s.addr}, func(app *API) { app.HTTP("GET /ping").Command(ok) })
	if err := srv.Serve(channel.Key{}, context.Background()); err == nil {
		t.Fatal("Serve() on a taken address succeeded")
	}
}

func TestExecServes(t *testing.T) {
	ready := make(chan string, 1)
	srv := New(Config{Addr: "127.0.0.1:0", OnReady: func(addr string) { ready <- addr }})
	app := boot.New(API{}, srv)
	app.HTTP("GET /ping").Command(ok)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- app.Exec(ctx) }()
	addr := <-ready
	resp, err := http.Get("http://" + addr + "/ping")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Errorf("status = %d", resp.StatusCode)
	}
	cancel()
	if err := <-done; err != nil {
		t.Errorf("Exec() = %v", err)
	}
}

func TestConfigTimeouts(t *testing.T) {
	def := New(Config{})
	if def.cfg.Addr != "127.0.0.1:8080" {
		t.Fatalf("default address = %q", def.cfg.Addr)
	}
	if def.cfg.ReadTimeout != 30*time.Second || def.cfg.IdleTimeout != 60*time.Second {
		t.Fatalf("defaults = ReadTimeout:%v IdleTimeout:%v", def.cfg.ReadTimeout, def.cfg.IdleTimeout)
	}
	custom := New(Config{ReadTimeout: 12 * time.Second, IdleTimeout: 25 * time.Second})
	if custom.cfg.ReadTimeout != 12*time.Second || custom.cfg.IdleTimeout != 25*time.Second {
		t.Fatalf("custom = ReadTimeout:%v IdleTimeout:%v", custom.cfg.ReadTimeout, custom.cfg.IdleTimeout)
	}
}

func TestShardedInFlightCount(t *testing.T) {
	srv := New(Config{})
	const workers = 32
	entered := make(chan struct{}, workers)
	release := make(chan struct{})
	h := srv.track(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		entered <- struct{}{}
		<-release
	}))
	var wg sync.WaitGroup
	for i := range workers {
		req := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/%d", i), nil)
		wg.Go(func() {
			h.ServeHTTP(httptest.NewRecorder(), req)
		})
	}
	for range workers {
		<-entered
	}
	if got := srv.inFlightCount(); got != workers {
		close(release)
		wg.Wait()
		t.Fatalf("inFlightCount = %d, want %d", got, workers)
	}
	close(release)
	wg.Wait()
	if got := srv.inFlightCount(); got != 0 {
		t.Fatalf("inFlightCount after completion = %d, want 0", got)
	}
}
