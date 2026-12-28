package web

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/go-origo/origo/core"
)

func TestRawResponses(t *testing.T) {
	h := handler(t, fullApp(t, Config{}))
	rec := do(h, "GET", "/raw/bytes", "")
	wantStatus(t, rec, 200)
	if rec.Header().Get("Content-Type") != "image/png" || rec.Body.String() != "\x89PNG" {
		t.Errorf("bytes: %q %q", rec.Header().Get("Content-Type"), rec.Body)
	}
	rec = do(h, "GET", "/raw/text", "")
	if rec.Header().Get("Content-Type") != "text/csv" || rec.Body.String() != "a,b\n1,2" {
		t.Errorf("text: %q %q", rec.Header().Get("Content-Type"), rec.Body)
	}
}

func TestCookies(t *testing.T) {
	h := handler(t, fullApp(t, Config{}))
	rec := do(h, "GET", "/cookies", "")
	wantStatus(t, rec, 204)
	var names []string
	for _, c := range rec.Result().Cookies() {
		names = append(names, c.Name+"="+c.Value)
	}
	if want := []string{"one=1", "ptr=2", "l1=3", "p1=4"}; !slices.Equal(names, want) {
		t.Errorf("cookies = %v, want %v", names, want)
	}
}

func TestBufferPool(t *testing.T) {
	b := getBuffer()
	b.Grow(maxPooledBuffer * 2)
	putBuffer(b)
	if again := getBuffer(); again.Cap() > maxPooledBuffer {
		t.Errorf("a big buffer came back from the pool")
	}
}

func TestHeaderSinkAndErrorTypeSwitch(t *testing.T) {
	sink := &headerSink{}
	if got := sink.snapshot(); got != nil {
		t.Fatalf("empty snapshot = %v, want nil", got)
	}

	var wg sync.WaitGroup
	for i := range 8 {
		wg.Go(func() {
			sink.WriteResponseHeader("X-Item", fmt.Sprint(i), true)
			_ = sink.snapshot()
		})
	}
	wg.Wait()
	if snap := sink.snapshot(); len(snap) != 8 {
		t.Fatalf("snapshot len = %d, want 8", len(snap))
	}
	sink.close()
	sink.WriteResponseHeader("X-After-Close", "ignored", false)
	if snap := sink.snapshot(); len(snap) != 0 {
		t.Fatalf("snapshot after close = %v, want empty", snap)
	}

	app, _ := build(t, Config{}, func(app *API) {
		app.HTTP("GET /check").Command(gone)
	})
	e, err := newEndpoint(app.Commands()[0], 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		err  error
		want int
	}{
		{"direct httpError", &httpError{http.StatusTeapot, "teapot", "short"}, http.StatusTeapot},
		{"wrapped httpError", fmt.Errorf("wrap: %w", &httpError{http.StatusUnsupportedMediaType, "bad", "bad"}), http.StatusUnsupportedMediaType},
		{"typed nil httpError", (*httpError)(nil), http.StatusInternalServerError},
		{"direct core.Error", &core.Error{Category: core.CategoryConflict, Code: "conflict", Message: "dup"}, http.StatusConflict},
		{"wrapped core.Error", fmt.Errorf("wrap: %w", &core.Error{Category: core.CategoryForbidden, Code: "no", Message: "no"}), http.StatusForbidden},
		{"typed nil core.Error", (*core.Error)(nil), http.StatusInternalServerError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			e.writeError(t.Context(), rec, tc.err)
			wantStatus(t, rec, tc.want)
		})
	}
}

func TestReplyBoolAndLargeContentLength(t *testing.T) {
	large := strings.Repeat("a", 5000)
	app, _ := build(t, Config{}, func(app *API) {
		app.HTTP("GET /true").Command(func(context.Context, core.NoInput) (bool, core.NoErrors) { return true, nil })
		app.HTTP("GET /false").Command(func(context.Context, core.NoInput) (bool, core.NoErrors) { return false, nil })
		app.HTTP("GET /ptr-true").Command(func(context.Context, core.NoInput) (*bool, core.NoErrors) {
			v := true
			return &v, nil
		})
		app.HTTP("GET /ptr-nil").Command(func(context.Context, core.NoInput) (*bool, core.NoErrors) { return nil, nil })
		app.HTTP("GET /large").Command(func(context.Context, core.NoInput) (string, core.NoErrors) { return large, nil })
	})
	h := handler(t, app)
	for _, tc := range []struct {
		path, want string
	}{
		{"/true", "true"},
		{"/false", "false"},
		{"/ptr-true", "true"},
		{"/ptr-nil", "null"},
	} {
		rec := do(h, http.MethodGet, tc.path, "")
		wantStatus(t, rec, http.StatusOK)
		if rec.Body.String() != tc.want || rec.Header().Get("Content-Type") != "application/json" {
			t.Fatalf("%s = %q (%q), want %q", tc.path, rec.Body.String(), rec.Header().Get("Content-Type"), tc.want)
		}
	}
	rec := do(h, http.MethodGet, "/large", "")
	wantStatus(t, rec, http.StatusOK)
	if got, want := rec.Header().Get("Content-Length"), strconv.Itoa(len(large)+2); got != want {
		t.Fatalf("Content-Length = %q, want %q", got, want)
	}
}
