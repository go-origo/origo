package core

import (
	"context"
	"strings"
	"testing"
)

func TestZeroChannelOptionFailsBuild(t *testing.T) {
	app := New(App{})
	app.HTTP("GET /x", HTTPOption{}).Command(func(context.Context, NoInput) (NoOutput, NoErrors) {
		return NoOutput{}, nil
	})
	if err := app.Build(); err == nil || !strings.Contains(err.Error(), "HTTP option 0 is empty") {
		t.Fatalf("Build = %v, want an empty option error", err)
	}
}
