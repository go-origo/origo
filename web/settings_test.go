package web_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/channel"
	"github.com/go-origo/origo/web"
)

type noteIn struct {
	Text string `json:"text"`
}

func echoNote(_ context.Context, in noteIn) (noteIn, core.NoErrors) { return in, nil }

func postJSON(t *testing.T, h http.Handler, path string, size int) int {
	t.Helper()
	body := `{"text":"` + strings.Repeat("a", size-len(`{"text":""}`)) + `"}`
	r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w.Code
}

func TestMaxBodyOverridesConfig(t *testing.T) {
	app := core.New(channel.Key{}, core.App{}, web.New(web.Config{MaxBodyBytes: 32}))
	app.HTTP("POST /default").Command(echoNote)
	app.HTTP("POST /bigger").Set(web.MaxBody, 128).Command(echoNote)
	app.HTTP("POST /smaller").Set(web.MaxBody, int64(16)).Command(echoNote)
	uploads := app.HTTP("/uploads").Set(web.MaxBody, 256).Branch()
	uploads.HTTP("POST /inherited").Command(echoNote)
	uploads.HTTP("POST /own").Set(web.MaxBody, 64).Command(echoNote)
	h, err := web.Handler(app)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		path string
		size int
		want int
	}{
		{"/default", 32, http.StatusOK},
		{"/default", 33, http.StatusRequestEntityTooLarge},
		{"/bigger", 128, http.StatusOK},
		{"/bigger", 129, http.StatusRequestEntityTooLarge},
		{"/smaller", 16, http.StatusOK},
		{"/smaller", 17, http.StatusRequestEntityTooLarge},
		{"/uploads/inherited", 256, http.StatusOK},
		{"/uploads/inherited", 257, http.StatusRequestEntityTooLarge},
		{"/uploads/own", 64, http.StatusOK},
		{"/uploads/own", 65, http.StatusRequestEntityTooLarge},
	} {
		if got := postJSON(t, h, tc.path, tc.size); got != tc.want {
			t.Errorf("%s with %d bytes: status %d, want %d", tc.path, tc.size, got, tc.want)
		}
	}
}

func TestMaxBodyLimitsRawHandler(t *testing.T) {
	read := func(w http.ResponseWriter, r *http.Request) {
		n, err := io.Copy(io.Discard, r.Body)
		if _, tooLarge := errors.AsType[*http.MaxBytesError](err); tooLarge {
			w.WriteHeader(http.StatusRequestEntityTooLarge)
			return
		}
		_, _ = io.WriteString(w, strings.Repeat("x", int(n)))
	}
	app := core.New(channel.Key{}, core.App{}, web.New(web.Config{MaxBodyBytes: 8}))
	app.HTTP("POST /raw").Handler(http.HandlerFunc(read))
	app.HTTP("POST /limited").Set(web.MaxBody, 16).Handler(http.HandlerFunc(read))
	h, err := web.Handler(app)
	if err != nil {
		t.Fatal(err)
	}
	// Without MaxBody a raw Handler reads the body unlimited, as before.
	if got := postJSON(t, h, "/raw", 64); got != http.StatusOK {
		t.Fatalf("/raw status %d", got)
	}
	if got := postJSON(t, h, "/limited", 16); got != http.StatusOK {
		t.Fatalf("/limited at limit: status %d", got)
	}
	if got := postJSON(t, h, "/limited", 17); got != http.StatusRequestEntityTooLarge {
		t.Fatalf("/limited over limit: status %d", got)
	}
}

func TestMaxBodyRejectsInvalidValues(t *testing.T) {
	for name, value := range map[string]any{
		"zero": 0, "negative": int64(-1), "string": "1MB", "uint": uint(10), "float": 1e6,
	} {
		t.Run(name, func(t *testing.T) {
			app := core.New(channel.Key{}, core.App{}, web.New(web.Config{}))
			app.HTTP("POST /x").Set(web.MaxBody, value).Command(echoNote)
			err := app.Build()
			if err == nil || !strings.Contains(err.Error(), "web.MaxBody") {
				t.Fatalf("err = %v", err)
			}
		})
	}
}

// slowBody sends size bytes of a JSON note in chunks spaced by gap.
type slowBody struct {
	data []byte
	gap  time.Duration
}

func (b *slowBody) Read(p []byte) (int, error) {
	if len(b.data) == 0 {
		return 0, io.EOF
	}
	time.Sleep(b.gap)
	n := copy(p[:min(len(p), 8)], b.data)
	b.data = b.data[n:]
	return n, nil
}

func TestReadTimeoutOverridesServer(t *testing.T) {
	app := core.New(channel.Key{}, core.App{}, web.New(web.Config{}))
	app.HTTP("POST /default").Command(echoNote)
	app.HTTP("POST /slow").Set(web.ReadTimeout, 5*time.Second).Command(echoNote)
	app.HTTP("POST /unlimited").Set(web.ReadTimeout, web.NoTimeout).Command(echoNote)
	h, err := web.Handler(app)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewUnstartedServer(h)
	srv.Config.ReadTimeout = 100 * time.Millisecond
	srv.Start()
	defer srv.Close()
	post := func(path string) error {
		body := &slowBody{data: []byte(`{"text":"` + strings.Repeat("a", 32) + `"}`), gap: 40 * time.Millisecond}
		resp, err := srv.Client().Post(srv.URL+path, "application/json", body)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return errors.New(resp.Status)
		}
		return nil
	}
	if err := post("/default"); err == nil {
		t.Fatal("/default: slow body passed the server's 100ms ReadTimeout")
	}
	if err := post("/slow"); err != nil {
		t.Fatalf("/slow: %v", err)
	}
	if err := post("/unlimited"); err != nil {
		t.Fatalf("/unlimited: %v", err)
	}
}

func TestWriteTimeoutOverridesServer(t *testing.T) {
	slow := func(ctx context.Context, _ core.NoInput) (noteIn, core.NoErrors) {
		time.Sleep(200 * time.Millisecond)
		return noteIn{Text: "late"}, nil
	}
	app := core.New(channel.Key{}, core.App{}, web.New(web.Config{}))
	app.HTTP("GET /default").Command(slow)
	app.HTTP("GET /bounded").Set(web.WriteTimeout, 50*time.Millisecond).Command(slow)
	h, err := web.Handler(app)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(h)
	defer srv.Close()
	get := func(path string) error {
		resp, err := srv.Client().Get(srv.URL + path)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		_, err = io.ReadAll(resp.Body)
		return err
	}
	if err := get("/default"); err != nil {
		t.Fatalf("/default: %v", err)
	}
	if err := get("/bounded"); err == nil {
		t.Fatal("/bounded: response written after its 50ms WriteTimeout")
	}
}

func TestTimeoutSettingsRejectInvalidValues(t *testing.T) {
	for name, set := range map[string]func(*core.App) *core.App{
		"read zero":     func(a *core.App) *core.App { return a.Set(web.ReadTimeout, time.Duration(0)) },
		"read negative": func(a *core.App) *core.App { return a.Set(web.ReadTimeout, -2*time.Second) },
		"read int":      func(a *core.App) *core.App { return a.Set(web.ReadTimeout, 30) },
		"write string":  func(a *core.App) *core.App { return a.Set(web.WriteTimeout, "1s") },
		"undocumented":  func(a *core.App) *core.App { return a.Set(web.Undocumented, "yes") },
	} {
		t.Run(name, func(t *testing.T) {
			app := core.New(channel.Key{}, core.App{}, web.New(web.Config{}))
			set(app).HTTP("POST /x").Command(echoNote)
			if err := app.Build(); err == nil || !strings.Contains(err.Error(), "web.") {
				t.Fatalf("err = %v", err)
			}
		})
	}
}

func TestUndocumentedLeavesOpenAPI(t *testing.T) {
	type internalStats struct {
		Hidden int `json:"hidden"`
	}
	stats := func(context.Context, core.NoInput) (internalStats, core.NoErrors) { return internalStats{}, nil }
	app := core.New(channel.Key{}, core.App{}, web.New(web.Config{}))
	app.HTTP("POST /notes").Command(echoNote)
	app.HTTP("GET /internal/stats").Set(web.Undocumented, true).Command(stats)
	ops := app.HTTP("/ops").Set(web.Undocumented, true).Branch()
	ops.HTTP("GET /health").Command(stats)
	// /x/{a} and /x/{a...} share one spec path; only the documented one counts.
	app.HTTP("GET /x/{a}").Set(web.Undocumented, true).Command(func(context.Context, struct {
		A string `json:"a"`
	}) (core.NoOutput, core.NoErrors) {
		return core.NoOutput{}, nil
	})
	app.HTTP("GET /x/{a...}").Command(func(context.Context, struct {
		A string `json:"a"`
	}) (core.NoOutput, core.NoErrors) {
		return core.NoOutput{}, nil
	})
	spec, err := web.Spec(app)
	if err != nil {
		t.Fatal(err)
	}
	doc := string(spec)
	for _, gone := range []string{"/internal/stats", "/ops/health", "internalStats", `"hidden"`} {
		if strings.Contains(doc, gone) {
			t.Errorf("spec still mentions %q", gone)
		}
	}
	if !strings.Contains(doc, `"/notes"`) {
		t.Error("spec lost /notes")
	}
	h, err := web.Handler(app)
	if err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/internal/stats", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("undocumented route status %d", w.Code)
	}
}
