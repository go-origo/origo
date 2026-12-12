// Package boot creates apps for origo.New, origo.Run and the tests of this module.
// Applications create apps through origo.New or origo.Run.
package boot

import (
	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/channel"
)

// New configures an app and its channels. S must be a struct that embeds
// core.Core[S] by value. For a non-struct S, New returns nil.
func New[S any](app S, channels ...core.Channel) *S {
	return NewWithValues(app, nil, channels...)
}

// NewWithValues is New with app values, which core.AppValue reads during an
// invocation. origo stores the state of its modules there.
func NewWithValues[S any](app S, values map[any]any, channels ...core.Channel) *S {
	chs := make([]any, len(channels))
	for i, ch := range channels {
		chs[i] = ch
	}
	self := &app
	if !channel.NewApp(self, chs, values) {
		return nil
	}
	return self
}
