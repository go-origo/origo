package web_test

import (
	"bufio"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/boot"
	"github.com/go-origo/origo/web"
)

type streamMissing struct {
	core.NotFound[streamMissing]
}

type streamIn struct {
	N    int  `json:"n" http:"query=n"`
	Fail bool `json:"fail" http:"query=fail"`
}

type streamItem struct {
	I int `json:"i"`
}

func streamApp(t testing.TB, stopped chan<- error) http.Handler {
	t.Helper()
	app := boot.New(core.App{}, web.New(web.Config{}))
	app.HTTP("GET /count").Stream(func(ctx context.Context, in streamIn, s *core.Stream[streamItem]) core.Err[streamMissing] {
		core.SetResponseHeader(ctx, "X-Before", "yes")
		for i := range in.N {
			if err := s.Send(streamItem{i}); err != nil {
				if stopped != nil {
					stopped <- err
				}
				return nil
			}
			core.SetResponseHeader(ctx, "X-After", "dropped")
		}
		if in.Fail {
			return streamMissing{}
		}
		return nil
	})
	h, err := web.Handler(app)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func TestStreamSSE(t *testing.T) {
	h := streamApp(t, nil)
	tests := []struct {
		name, query string
		status      int
		contentType string
		body        string
	}{
		{"items then done", "?n=2", 200, "text/event-stream",
			"event: item\ndata: {\"i\":0}\n\nevent: item\ndata: {\"i\":1}\n\nevent: done\ndata: null\n\n"},
		{"no items", "?n=0", 200, "text/event-stream", "event: done\ndata: null\n\n"},
		{"error before the first item", "?n=0&fail=true", 404, "application/problem+json", ""},
		{"error after items", "?n=1&fail=true", 200, "text/event-stream", "event: item\ndata: {\"i\":0}\n\nevent: error\ndata: {"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rec := doReq(h, "GET", "/count"+tt.query, "")
			if rec.Code != tt.status || rec.Header().Get("Content-Type") != tt.contentType {
				t.Fatalf("status %d, content type %q, body %q", rec.Code, rec.Header().Get("Content-Type"), rec.Body.String())
			}
			if !strings.HasPrefix(rec.Body.String(), tt.body) {
				t.Fatalf("body %q, want prefix %q", rec.Body.String(), tt.body)
			}
			if rec.Header().Get("X-Before") != "yes" || rec.Header().Get("X-After") != "" {
				t.Fatalf("headers %v", rec.Header())
			}
		})
	}
	rec := doReq(h, "GET", "/count?n=1&fail=true", "")
	_, data, _ := strings.Cut(rec.Body.String(), "event: error\ndata: ")
	var problem map[string]any
	if err := json.Unmarshal([]byte(strings.TrimSpace(data)), &problem); err != nil || problem["status"] != float64(404) {
		t.Fatalf("error event %q: %v", data, err)
	}
}

func TestStreamClientGone(t *testing.T) {
	stopped := make(chan error, 1)
	srv := httptest.NewServer(streamApp(t, stopped))
	defer srv.Close()
	ctx, cancel := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(ctx, "GET", srv.URL+"/count?n=1000000000", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	line, err := bufio.NewReader(resp.Body).ReadString('\n')
	if err != nil || line != "event: item\n" {
		t.Fatalf("first line %q: %v", line, err)
	}
	cancel()
	_ = resp.Body.Close()
	select {
	case err := <-stopped:
		if err == nil {
			t.Fatal("Send succeeded after the client left")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the command kept streaming after the client left")
	}
}

func TestStreamOpenAPI(t *testing.T) {
	app := boot.New(core.App{}, web.New(web.Config{}))
	app.HTTP("GET /count").Stream(func(context.Context, streamIn, *core.Stream[streamItem]) core.Err[streamMissing] { return nil })
	spec, err := web.Spec(app)
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Paths map[string]map[string]struct {
			Responses map[string]struct {
				Content map[string]any `json:"content"`
			} `json:"responses"`
		} `json:"paths"`
	}
	if err := json.Unmarshal(spec, &doc); err != nil {
		t.Fatal(err)
	}
	op := doc.Paths["/count"]["get"]
	if _, ok := op.Responses["200"].Content["text/event-stream"]; !ok || len(op.Responses["200"].Content) != 1 {
		t.Fatalf("200 content %v", op.Responses["200"].Content)
	}
	if _, ok := op.Responses["404"].Content["application/problem+json"]; !ok {
		t.Fatalf("404 content %v", op.Responses["404"].Content)
	}
}

type streamWriter struct {
	discardWriter
	events int
}

func (w *streamWriter) Flush() { w.events++ }

func BenchmarkStreamSSE(b *testing.B) {
	h := streamApp(b, nil)
	for _, n := range []int{10, 1000, 100000} {
		b.Run(fmt.Sprint(n), func(b *testing.B) {
			req := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/count?n=%d", n), nil)
			w := &streamWriter{}
			w.header = make(http.Header)
			b.ReportAllocs()
			for b.Loop() {
				w.reset()
				w.events = 0
				h.ServeHTTP(w, req)
				if w.events != n+2 {
					b.Fatalf("got %d flushes, want %d", w.events, n+2)
				}
			}
		})
	}
}

func TestStreamEncodingFailure(t *testing.T) {
	type item struct {
		Delay time.Duration `json:"delay"`
		Value float64       `json:"value"`
	}
	app := boot.New(core.App{}, web.New(web.Config{}))
	app.HTTP("GET /values").Stream(func(_ context.Context, in streamIn, s *core.Stream[item]) core.NoErrors {
		if in.N > 0 {
			if err := s.Send(item{Delay: time.Second}); err != nil {
				return err
			}
		}
		return s.Send(item{Delay: 99 * time.Second, Value: math.NaN()})
	})
	h, err := web.Handler(app)
	if err != nil {
		t.Fatal(err)
	}
	first := doReq(h, "GET", "/values", "")
	if first.Code != http.StatusInternalServerError || first.Header().Get("Content-Type") != "application/problem+json" {
		t.Fatalf("first item: %d %v %s", first.Code, first.Header(), first.Body)
	}
	late := doReq(h, "GET", "/values?n=1", "")
	want := "event: item\ndata: " + `{"delay":"1s","value":0}` + "\n\nevent: error\ndata: "
	problem, ok := strings.CutPrefix(late.Body.String(), want)
	if !ok || !jsontext.Value(problem).IsValid() || !strings.HasSuffix(problem, "\n\n") {
		t.Fatalf("partial item or invalid error event: %q", late.Body)
	}
}
