package web_test

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/channel"
	"github.com/go-origo/origo/web"
)

type optionsApp struct {
	core.Core[optionsApp]
	web.HTTPOptions[optionsApp]
}

func TestHTTPOptionsMethods(t *testing.T) {
	app := core.New(channel.Key{}, optionsApp{}, web.New(web.Config{MaxBodyBytes: 32}))
	app.HTTP("POST /bigger").MaxBody(128).HTTPReadTimeout(time.Minute).HTTPWriteTimeout(time.Minute).Command(echoNote)
	internal := app.HTTP("/internal").Undocumented().Branch()
	internal.HTTP("POST /notes").Command(echoNote)
	h, err := web.Handler(app)
	if err != nil {
		t.Fatal(err)
	}
	if got := postJSON(t, h, "/bigger", 128); got != http.StatusOK {
		t.Fatalf("/bigger status %d", got)
	}
	if got := postJSON(t, h, "/bigger", 129); got != http.StatusRequestEntityTooLarge {
		t.Fatalf("/bigger over limit status %d", got)
	}
	spec, err := web.Spec(app)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(spec), "/internal/notes") {
		t.Fatal("Undocumented() branch is in the spec")
	}
}

func TestHTTPOptionsValidatedAtBuild(t *testing.T) {
	app := core.New(channel.Key{}, optionsApp{}, web.New(web.Config{}))
	app.HTTP("POST /x").MaxBody(0).Command(echoNote)
	if err := app.Build(); err == nil || !strings.Contains(err.Error(), "options_test.go") || !strings.Contains(err.Error(), "web.MaxBody must be positive") {
		t.Fatalf("err = %v", err)
	}
}
