// Package boot creates apps for origo.Run and for the tests of this module.
// Applications never create an app themselves: origo.Run does.
package boot

import (
	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/channel"
)

// FromOptions is set by origo. It builds the app described by an origo.Options value
// and registers its routes, without running it. internal/origotest is its typed form.
var FromOptions func(options any) any

// New configures an app and its channels. S must be a struct that embeds
// core.Core[S] by value. For a non-struct S, New returns nil.
func New[S any](app S, channels ...core.Channel) *S {
	chs := make([]any, len(channels))
	for i, ch := range channels {
		chs[i] = ch
	}
	self := &app
	if !channel.NewApp(self, chs) {
		return nil
	}
	return self
}
