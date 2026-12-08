package mcp_test

import (
	"context"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/channel"
	"github.com/go-origo/origo/mcp"
)

func TestMainIgnoresOtherArguments(t *testing.T) {
	_, srv := newApp(t, mcp.Config{})
	for _, args := range [][]string{nil, {"other"}, {"mcp", "x"}} {
		if done, err := srv.Main(channel.Key{}, context.Background(), args); done || err != nil {
			t.Fatalf("Main(%q) = %v, %v", args, done, err)
		}
	}
	if srv.Name() != "mcp" {
		t.Fatalf("Name = %q", srv.Name())
	}
}

type signalWriter chan struct{}

func (w signalWriter) Write(p []byte) (int, error) {
	select {
	case w <- struct{}{}:
	default:
	}
	return len(p), nil
}

type signalReader struct {
	r    io.Reader
	done chan struct{}
}

func (s *signalReader) Read(p []byte) (int, error) {
	n, err := s.r.Read(p)
	if err != nil {
		close(s.done)
	}
	return n, err
}

func TestStdioShutdownOnCancel(t *testing.T) {
	pr, pw := io.Pipe()
	in := &signalReader{r: pr, done: make(chan struct{})}
	out := make(signalWriter, 1)
	_, srv := newApp(t, mcp.Config{In: in, Out: out})
	ctx, cancel := context.WithCancel(context.Background())
	type result struct {
		done bool
		err  error
	}
	res := make(chan result, 1)
	go func() {
		d, err := srv.Main(channel.Key{}, ctx, []string{"mcp"})
		res <- result{d, err}
	}()
	if _, err := pw.Write([]byte(`{"jsonrpc":"2.0","id":1,"method":"ping"}` + "\n")); err != nil {
		t.Fatal(err)
	}
	select {
	case <-out:
	case <-time.After(5 * time.Second):
		t.Fatal("no answer")
	}
	cancel() // the pipe is still open and blocked in Read
	select {
	case r := <-res:
		if !r.done || r.err != nil {
			t.Fatalf("Main = %v, %v", r.done, r.err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Main did not return after cancel while In was blocked")
	}
	_ = pw.Close()
	select {
	case <-in.done:
	case <-time.After(5 * time.Second):
		t.Fatal("the reading goroutine leaked after In was closed")
	}
}

func TestStdioEndsAtEOF(t *testing.T) {
	out := stdio(t, mcp.Config{}, initReq, listReq, callReq("echo", `{"name":"bob"}`))
	if len(out) != 3 {
		t.Fatalf("output = %q", out)
	}
	for _, line := range out {
		if strings.ContainsAny(line, "\r") || parse(t, []byte(line)).Error != nil {
			t.Fatalf("bad line %q", line)
		}
	}
}

type authDenied struct {
	core.Unauthenticated[authDenied]
}

type authedUser string

func TestStdioOversizedLineRecovers(t *testing.T) {
	oversized := `{"jsonrpc":"2.0","id":1,"method":"` + strings.Repeat("x", (1<<20)+64) + `"}`
	ping := `{"jsonrpc":"2.0","id":2,"method":"ping"}`
	out := stdio(t, mcp.Config{}, oversized, ping)
	if len(out) != 2 {
		t.Fatalf("output lines = %d (%q), want 2", len(out), out)
	}
	r1 := parse(t, []byte(out[0]))
	if string(r1.ID) != "null" || r1.Error == nil || r1.Error.Code != -32600 || r1.Error.Message != "request too large" {
		t.Fatalf("oversized response = %+v (id=%s)", r1, r1.ID)
	}
	r2 := parse(t, []byte(out[1]))
	if string(r2.ID) != "2" || r2.Error != nil {
		t.Fatalf("subsequent ping response = %+v (id=%s)", r2, r2.ID)
	}
}
