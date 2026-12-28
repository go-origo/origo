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
	return NewWith(app, nil, nil, nil, channels...)
}

// NewWithEvents binds a fresh dispatcher to the app before route registration.
func NewWithEvents[S any](app S, events *core.Events, channels ...core.Channel) *S {
	return NewWith(app, nil, events, nil, channels...)
}

// NewWith is New with app values, which core.AppValue reads during an invocation
// (origo stores the state of its modules there), an event dispatcher, and a setup that
// runs after those of the extensions, nil for none.
func NewWith[S any](app S, values map[any]any, events *core.Events, setup func(*core.App) error, channels ...core.Channel) *S {
	chs := make([]any, len(channels))
	for i, ch := range channels {
		chs[i] = ch
	}
	var setupAny func(any) error
	if setup != nil {
		setupAny = func(app any) error { return setup(app.(*core.App)) }
	}
	self := &app
	if !channel.NewApp(self, chs, values, events, setupAny) {
		return nil
	}
	return self
}
