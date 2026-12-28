// Package webhook is the channel of origo/notification that posts JSON to one URL. Add it in
// bootstrap:
//
//	origo.Section[notification.Config](cfg).Channels = []notification.Channel{webhook.Channel}
//
// For webhooks that the customers of an app manage, with signatures, a log and retries over
// days, use origo/webhook instead.
package webhook

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"strings"

	"github.com/go-origo/origo/internal/channel"
	"github.com/go-origo/origo/notification"
	"github.com/go-origo/origo/notification/internal/post"
)

// Router is a user with a webhook. An empty URL skips the user.
type Router interface {
	WebhookRoute() string
}

// Channel sends each Message, under the name "webhook". The request has the header
// Idempotency-Key, the same each time a worker tries again.
var Channel = notification.NewChannel("webhook",
	func(u Router) post.URL { return post.URL(u.WebhookRoute()) },
	func(ctx context.Context, to post.URL, m Message) error {
		body, err := m.body()
		if err != nil {
			return err
		}
		return post.JSON(ctx, to, m.Headers, body, false)
	})

// Message is the request of a webhook.
type Message struct {
	// Payload is the body, which must encode as JSON. A jsontext.Value is posted byte for
	// byte, also from a queue: encode the body yourself to sign it, and put the signature
	// in Headers.
	Payload any
	// Headers are added to the request. The queue stores them with the message.
	Headers map[string]string
}

func (m Message) body() ([]byte, error) {
	if raw, ok := m.Payload.(jsontext.Value); ok && len(raw) > 0 {
		if !raw.IsValid() {
			return nil, errors.New("the Payload is not valid JSON")
		}
		return bytes.Clone(raw), nil
	}
	body, err := channel.MarshalJSON(m.Payload)
	if err != nil {
		return nil, fmt.Errorf("encode the Payload: %w", err)
	}
	return body, nil
}

// Validate checks the payload and the headers. Send calls it before anything is sent or
// queued.
func (m Message) Validate(context.Context) error {
	for name, value := range m.Headers {
		if !validHeader(name, value) {
			return errors.New("invalid header in the webhook message")
		}
	}
	_, err := m.body()
	return err
}

func validHeader(name, value string) bool {
	const chars = "!#$%&'*+-.^_`|~0123456789abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ"
	return name != "" && strings.Trim(name, chars) == "" &&
		!strings.ContainsFunc(value, func(r rune) bool { return r < ' ' && r != '\t' || r == 0x7f })
}

// stored is a Message in the queue. The body is in base64: a JSONB column would reorder the
// keys of a JSON one, and break its signature.
type stored struct {
	Headers map[string]string `json:"headers,omitzero"`
	Body    []byte            `json:"body"`
}

// MarshalJSON encodes m for the queue.
func (m Message) MarshalJSON() ([]byte, error) {
	body, err := m.body()
	if err != nil {
		return nil, err
	}
	return channel.MarshalJSON(stored{m.Headers, body})
}

// UnmarshalJSON decodes what MarshalJSON returned.
func (m *Message) UnmarshalJSON(data []byte) error {
	var s stored
	if err := channel.UnmarshalJSON(data, &s); err != nil {
		return err
	}
	m.Payload, m.Headers = jsontext.Value(s.Body), s.Headers
	return nil
}
