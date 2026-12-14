package ws

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/boot"
	"github.com/go-origo/origo/internal/channel"
	"github.com/go-origo/origo/web"
)

type tickIn struct {
	N int `json:"n"`
}

type tick struct {
	I int `json:"i"`
}

type tooMany struct{ core.Limited[tooMany] }

func tickStream(_ context.Context, in tickIn, s *core.Stream[tick]) core.Err[tooMany] {
	for i := range in.N {
		if err := s.Send(tick{i}); err != nil {
			return err
		}
	}
	if in.N == 2 {
		return tooMany{}
	}
	return nil
}

// foreverStream sends one item, then waits until its context ends and reports it on done.
func foreverStream(done chan<- struct{}) func(context.Context, core.NoInput, *core.Stream[tick]) core.NoErrors {
	return func(ctx context.Context, _ core.NoInput, s *core.Stream[tick]) core.NoErrors {
		_ = s.Send(tick{})
		<-ctx.Done()
		done <- struct{}{}
		return nil
	}
}

func newStreamServer(t *testing.T, done chan struct{}) (*Server, *httptest.Server) {
	t.Helper()
	ch := New(Config{})
	app := boot.New(core.App{}, ch)
	app.WS("tick").Stream(tickStream)
	app.WS("forever").Stream(foreverStream(done))
	h, err := Handler(app)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return ch, srv
}

func encode(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v, json.Deterministic(true))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestStreamItemsAndEnd(t *testing.T) {
	_, srv := newStreamServer(t, make(chan struct{}, 1))
	c := dial(t, srv, nil)
	c.send(t, true, opText, []byte(`{"id":1,"method":"tick","input":{"n":3}}`))
	for i := range 3 {
		if got := encode(t, c.reply(t, opText)); got != `{"id":1,"item":{"i":`+string(rune('0'+i))+`}}` {
			t.Fatalf("item %d: %s", i, got)
		}
	}
	if got := encode(t, c.reply(t, opText)); got != `{"id":1,"output":null}` {
		t.Fatalf("end: %s", got)
	}

	c.send(t, true, opText, []byte(`{"id":"e","method":"tick","input":{"n":2}}`))
	c.reply(t, opText)
	c.reply(t, opText)
	if got := encode(t, c.reply(t, opText)); got != `{"error":{"category":"limited","code":"too_many","data":{},"message":"too many"},"id":"e"}` {
		t.Fatalf("error after items: %s", got)
	}

	// The id is free again once the final reply is read.
	c.send(t, true, opText, []byte(`{"id":1,"method":"tick","input":{"n":0}}`))
	if got := encode(t, c.reply(t, opText)); got != `{"id":1,"output":null}` {
		t.Fatalf("reused id: %s", got)
	}
}

func TestStreamCancel(t *testing.T) {
	done := make(chan struct{}, 1)
	_, srv := newStreamServer(t, done)
	c := dial(t, srv, nil)
	c.send(t, true, opText, []byte(`{"id":1,"method":"forever"}`))
	if got := encode(t, c.reply(t, opText)); got != `{"id":1,"item":{"i":0}}` {
		t.Fatalf("item: %s", got)
	}
	if got := encode(t, c.call(t, `{"id":1,"method":"forever"}`)); got != `{"error":{"category":"invalid","code":"duplicate_id","message":"a call with this id is still running"},"id":1}` {
		t.Fatalf("duplicate id: %s", got)
	}
	if got := encode(t, c.call(t, `{"id":2,"method":"$cancel","input":{"id":"1"}}`)); got != `{"id":2,"output":null}` {
		t.Fatalf("cancel of an unknown id: %s", got)
	}
	select {
	case <-done:
		t.Fatal(`"1" canceled call 1`)
	case <-time.After(20 * time.Millisecond):
	}
	// The server cancels call 1 before it answers $cancel, so the stream's
	// final reply may come first: replies to different ids have no order.
	c.send(t, true, opText, []byte(`{"id":3,"method":"$cancel","input":{"id":1}}`))
	got := []string{encode(t, c.reply(t, opText)), encode(t, c.reply(t, opText))}
	slices.Sort(got)
	if want := []string{`{"id":1,"output":null}`, `{"id":3,"output":null}`}; !slices.Equal(got, want) {
		t.Fatalf("cancel and canceled stream end: %s, want %s in any order", got, want)
	}
	<-done
	if got := encode(t, c.call(t, `{"id":4,"method":"$cancel","input":{}}`)); got != `{"error":{"category":"invalid","code":"bad_request","message":"$cancel takes {\"id\": string or number}"},"id":4}` {
		t.Fatalf("bad cancel: %s", got)
	}
}

func TestStreamStopsWhenConnectionCloses(t *testing.T) {
	done := make(chan struct{}, 1)
	_, srv := newStreamServer(t, done)
	c := dial(t, srv, nil)
	c.send(t, true, opText, []byte(`{"id":1,"method":"forever"}`))
	c.reply(t, opText)
	c.nc.Close()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the stream kept running after the connection closed")
	}
}

func TestStreamCanceledOnDrain(t *testing.T) {
	done := make(chan struct{}, 1)
	ch, srv := newStreamServer(t, done)
	c := dial(t, srv, nil)
	c.send(t, true, opText, []byte(`{"id":1,"method":"forever"}`))
	c.reply(t, opText)
	ch.DrainHTTP(channel.Key{})
	<-done
	if got := encode(t, c.reply(t, opText)); got != `{"id":1,"output":null}` {
		t.Fatalf("drained stream end: %s", got)
	}
	c.expectClose(t, closeGoingAway)
}

func TestStreamShutdownWithExec(t *testing.T) {
	done := make(chan struct{}, 1)
	addr, stop := serveWeb(t, web.Config{ShutdownTimeout: time.Minute}, func(app *core.App) {
		app.WS("forever").Stream(foreverStream(done))
	})
	c := dialAddr(t, addr, "/ws", nil)
	c.send(t, true, opText, []byte(`{"id":1,"method":"forever"}`))
	c.reply(t, opText)
	start := time.Now()
	if err := stop(); err != nil {
		t.Fatal(err)
	}
	<-done
	if time.Since(start) > 5*time.Second {
		t.Fatal("shutdown waited for the stream")
	}
}

func TestStreamMethodsList(t *testing.T) {
	_, srv := newStreamServer(t, make(chan struct{}, 1))
	c := dial(t, srv, nil)
	got := c.call(t, `{"id":1,"method":"$methods"}`)
	var tickInfo map[string]any
	for _, m := range got["output"].([]any) {
		if m := m.(map[string]any); m["method"] == "tick" {
			tickInfo = m
		}
	}
	if tickInfo["stream"] != true || tickInfo["outputSchema"].(map[string]any)["$ref"] != "#/$defs/tick" {
		t.Fatalf("tick = %v", tickInfo)
	}
}

func BenchmarkStreamDispatch(b *testing.B) {
	s := New(Config{})
	app := boot.New(core.App{}, s)
	app.WS("tick").Stream(tickStream)
	if err := app.Build(); err != nil {
		b.Fatal(err)
	}
	r := handshakeRequest()
	req, err := parseRequest([]byte(`{"id":1,"method":"tick","input":{"n":1000}}`))
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	for b.Loop() {
		count := 0
		s.stream(b.Context(), r, s.methods["tick"], req, func([]byte) bool {
			count++
			return true
		})
		if count != 1000 {
			b.Fatalf("got %d items", count)
		}
	}
}

func TestStreamFrameReuse(t *testing.T) {
	type item struct {
		Text  string        `json:"text"`
		Delay time.Duration `json:"delay"`
	}
	items := []item{{strings.Repeat("a\n", 4096), time.Minute}, {"x", time.Second}}
	s := New(Config{})
	app := boot.New(core.App{}, s)
	app.WS("values").Stream(func(_ context.Context, _ core.NoInput, stream *core.Stream[item]) core.NoErrors {
		for _, v := range items {
			if err := stream.Send(v); err != nil {
				return err
			}
		}
		return nil
	})
	if err := app.Build(); err != nil {
		t.Fatal(err)
	}
	for _, raw := range []string{`{"method":"values"}`, `{"method":"values","id":"a\"b"}`} {
		req, err := parseRequest([]byte(raw))
		if err != nil {
			t.Fatal(err)
		}
		n := 0
		final := s.stream(t.Context(), handshakeRequest(), s.methods["values"], req, func(frame []byte) bool {
			data, err := channel.MarshalJSON(items[n])
			if err != nil || !bytes.Equal(frame, reply(req.ID, "item", data)) {
				t.Fatalf("frame %d: %s, %v", n, frame, err)
			}
			n++
			return true
		})
		if n != len(items) || !bytes.Equal(final, reply(req.ID, "output", []byte("null"))) {
			t.Fatalf("got %d items and %s", n, final)
		}
	}
}
