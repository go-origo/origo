package core

import (
	"testing"

	"github.com/go-origo/origo/internal/channel"
)

func TestHasChannel(t *testing.T) {
	app := New(App{}, &testChannel{name: "cli"})
	if !app.HasChannel(channel.Key{}, "cli") || app.HasChannel(channel.Key{}, "http") {
		t.Error("HasChannel does not follow the channels of the app")
	}
	var unset Ext[App]
	if unset.HasChannel(channel.Key{}, "cli") {
		t.Error("an extension without an app has a channel")
	}
}
