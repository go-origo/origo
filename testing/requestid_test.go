package origotest_test

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"testing"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/channel"
	origotest "github.com/go-origo/origo/testing"
	"github.com/go-origo/origo/web"
	"github.com/go-origo/origo/web/middleware"
)

// TestInternalErrorLogCarriesRequestID checks that the X-Request-Id a client
// gets with a generic internal error appears on the server log line holding
// the real cause.
func TestInternalErrorLogCarriesRequestID(t *testing.T) {
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	c := origotest.New(t, origo.Options[core.App]{
		Config: origo.Config{Channels: []core.Channel{web.New(web.Config{Middleware: []func(http.Handler) http.Handler{middleware.RequestID()}})}},
		Register: func(app *core.App) {
			app.HTTP("POST /fail").Command(func(context.Context, core.NoInput) (core.NoOutput, core.NoErrors) {
				return core.NoOutput{}, errors.New("db timeout")
			})
		},
	})

	r := c.HTTP("POST /fail").Category(core.CategoryInternal)
	id := r.Headers.Get("X-Request-Id")
	if id == "" {
		t.Fatal("response has no X-Request-Id")
	}
	var line map[string]any
	for l := range strings.Lines(logs.String()) {
		if strings.Contains(l, "db timeout") {
			if err := channel.UnmarshalJSON([]byte(l), &line); err != nil {
				t.Fatal(err)
			}
		}
	}
	if line == nil {
		t.Fatalf("no log line with the cause; logs:\n%s", logs.String())
	}
	if line["request_id"] != id {
		t.Fatalf("log request_id = %v, want %q", line["request_id"], id)
	}
}
