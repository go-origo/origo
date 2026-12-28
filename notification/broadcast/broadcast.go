// Package broadcast is the channel of origo/notification that tells the connected clients of
// a user, over the broker of the app. Add it in bootstrap:
//
//	origo.Section[notification.Config](cfg).Channels = []notification.Channel{broadcast.Channel}
//
// A user is reached by the key of notification.Notifiable, and a subscription lets clients
// follow their own:
//
//	a.WS("notifications").Subscribe(broadcast.Event, func(_ context.Context, in struct {
//		User models.User `ext:"auth"`
//	}) (string, core.NoErrors) {
//		return in.User.NotificationKey(), nil
//	})
//
// Nothing is kept for a client that is not connected, so send an inbox.Message too: both
// carry the same ID.
package broadcast

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"time"

	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/channel"
	"github.com/go-origo/origo/notification"
	"github.com/go-origo/origo/notification/internal/key"
)

// Message is what a notification sends to the clients of its user.
type Message struct {
	// Type tells the client what happened, such as "invoice.paid".
	Type string `json:"type"`
	// Data is what the client shows. It must encode as JSON.
	Data any `json:"data"`
}

// Payload is what the clients subscribed to Event receive.
type Payload struct {
	// ID is that of the notification in the inbox too, to mark it as read.
	ID        string         `json:"id"`
	Type      string         `json:"type"`
	Data      jsontext.Value `json:"data"`
	CreatedAt time.Time      `json:"created_at"`
}

// Event is dispatched for each Message, keyed by the NotificationKey of the user. Without a
// subscription or a listener in the app, it reaches nobody.
var Event = core.KeyedEvent[Payload]("notification.broadcast")

// Channel sends each Message, under the name "broadcast". Inside db.Transaction it leaves
// after the commit.
var Channel = notification.NewChannel("broadcast",
	func(u notification.Notifiable) key.Key { return key.Key(u.NotificationKey()) },
	func(ctx context.Context, to key.Key, m Message) error {
		data, err := channel.MarshalJSON(m.Data)
		if err != nil {
			return err
		}
		d := notification.DeliveryOf(ctx)
		return Event.Dispatch(ctx, string(to), Payload{d.ID, m.Type, data, d.CreatedAt})
	})

// Validate checks the message. Send calls it before anything is sent or queued.
func (m Message) Validate(context.Context) error {
	if m.Type == "" {
		return errors.New("the Type of the broadcast message is empty")
	}
	if _, err := channel.MarshalJSON(m.Data); err != nil {
		return fmt.Errorf("encode the Data: %w", err)
	}
	return nil
}

// UnmarshalJSON keeps Data as it was encoded, with its large numbers.
func (m *Message) UnmarshalJSON(data []byte) error {
	var s struct {
		Type string         `json:"type"`
		Data jsontext.Value `json:"data"`
	}
	if err := channel.UnmarshalJSON(data, &s); err != nil {
		return err
	}
	m.Type, m.Data = s.Type, s.Data
	return nil
}
