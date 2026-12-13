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
	return NewWith(app, nil, nil, channels...)
}

// NewWithEvents binds a fresh dispatcher to the app before route registration.
func NewWithEvents[S any](app S, events *core.Events, channels ...core.Channel) *S {
	return NewWith(app, nil, events, channels...)
}

// NewWith is New with app values, which core.AppValue reads during an invocation
// (origo stores the state of its modules there), and an event dispatcher.
func NewWith[S any](app S, values map[any]any, events *core.Events, channels ...core.Channel) *S {
	chs := make([]any, len(channels))
	for i, ch := range channels {
		chs[i] = ch
	}
	self := &app
	if !channel.NewApp(self, chs, values, events) {
		return nil
	}
	return self
}
