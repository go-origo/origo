package passkeys

import (
	"context"
	"log/slog"

	"github.com/go-origo/origo/core"
)

// The events of the package. An error of a listener is logged and stops nothing. Name one
// with Event:
//
//	a.On(passkeys.Event[passkeys.Registered[models.User]]()).Command(listeners.MailAboutPasskey)
//
// Their JSON leaves the user out, so a listener on a queue gets an empty one.
type (
	// Registered is dispatched when Register stored a passkey.
	Registered[U any] struct {
		User    U       `json:"-"`
		Passkey Passkey `json:"passkey"`
	}
	// Verified is dispatched when Verify or Confirm accepted a passkey, before the login.
	Verified[U any] struct {
		User    U       `json:"-"`
		Passkey Passkey `json:"passkey"`
	}
	// Deleted is dispatched when Delete removed a passkey.
	Deleted[U any] struct {
		User    U       `json:"-"`
		Passkey Passkey `json:"passkey"`
	}
)

type event interface{ eventName() string }

func (Registered[U]) eventName() string { return "passkeys.registered" }
func (Verified[U]) eventName() string   { return "passkeys.verified" }
func (Deleted[U]) eventName() string    { return "passkeys.deleted" }

// Event returns the origo event whose payload is E, one of the types above.
func Event[E event]() core.Event[E] {
	var e E
	return core.Event[E](e.eventName())
}

func dispatch[E event](ctx context.Context, e E) {
	if err := Event[E]().Dispatch(ctx, e); err != nil {
		slog.ErrorContext(ctx, "passkeys: a listener failed", "event", e.eventName(), "error", err)
	}
}
