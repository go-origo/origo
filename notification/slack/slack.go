// Package slack is the channel of origo/notification that posts to Slack incoming webhooks,
// or to compatible ones. Add it in bootstrap:
//
//	origo.Section[notification.Config](cfg).Channels = []notification.Channel{slack.Channel}
//
// A user with a SlackRoute method gets the messages on their own webhook:
//
//	func (u User) SlackRoute() string { return u.SlackWebhookURL }
//
// The channel of a team is a recipient without a user, here at NOTIFICATION_SLACK_URL:
//
//	err := notification.Send(ctx, n, notification.Route("slack", notification.DefaultRoute))
//
// The jobs table holds the URL of a user's webhook, which is a secret, with a queued message;
// DefaultRoute keeps the configured one out of it.
package slack

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/go-origo/origo/internal/channel"
	"github.com/go-origo/origo/notification"
	"github.com/go-origo/origo/notification/internal/post"
)

// Router is a user with a Slack webhook. An empty URL skips the user.
type Router interface {
	SlackRoute() string
}

// Channel sends each Message, under the name "slack".
var Channel = notification.NewChannel("slack",
	func(u Router) post.URL { return post.URL(u.SlackRoute()) },
	func(ctx context.Context, to post.URL, m Message) error {
		body, err := channel.MarshalJSON(m)
		if err != nil {
			return err
		}
		// Slack says why it refuses a message in a word, such as invalid_blocks.
		return post.JSON(ctx, to, nil, body, true)
	})

// Message is a message for a Slack incoming webhook. Its methods append blocks and return a
// new copy:
//
//	slack.Message{Text: "Invoice paid"}.
//		Header("Invoice paid").
//		Section("*" + slack.Escape(customer) + "* paid $42").
//		Button("Open", invoiceURL)
type Message struct {
	// Text is the message, or what notifications show of one with Blocks. It is mrkdwn: pass
	// what users wrote through Escape.
	Text string `json:"text,omitzero"`
	// Blocks are Block Kit blocks, at most 50.
	Blocks []map[string]any `json:"blocks,omitzero"`
}

func (m Message) block(b map[string]any) Message {
	m.Blocks = append(m.Blocks[:len(m.Blocks):len(m.Blocks)], b)
	return m
}

func text(kind, s string) map[string]any { return map[string]any{"type": kind, "text": s} }

// Header appends a title in plain text.
func (m Message) Header(s string) Message {
	return m.block(map[string]any{"type": "header", "text": text("plain_text", s)})
}

// Section appends a paragraph of mrkdwn.
func (m Message) Section(s string) Message {
	return m.block(map[string]any{"type": "section", "text": text("mrkdwn", s)})
}

// Context appends a line of small mrkdwn.
func (m Message) Context(s string) Message {
	return m.block(map[string]any{"type": "context", "elements": []any{text("mrkdwn", s)}})
}

// Divider appends a line between blocks.
func (m Message) Divider() Message { return m.block(map[string]any{"type": "divider"}) }

// Button appends a button that opens link.
func (m Message) Button(label, link string) Message {
	return m.block(map[string]any{"type": "actions", "elements": []any{
		map[string]any{"type": "button", "text": text("plain_text", label), "url": link},
	}})
}

var escaper = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;")

// Escape escapes text for mrkdwn, so that what a user wrote can't mention a channel, as
// <!channel> does, or disguise a link.
func Escape(s string) string { return escaper.Replace(s) }

// The limits of Block Kit, in characters but for maxBlocks.
const (
	maxBlocks = 50
	maxText   = 3000 // also of a URL
	maxHeader = 150
	maxButton = 75
	// All the markdown blocks of a message together.
	maxMarkdown = 12000
)

// Validate refuses what Slack would refuse. Send calls it before anything is sent or queued.
func (m Message) Validate(context.Context) error {
	if m.Text == "" && len(m.Blocks) == 0 {
		return errors.New("the Slack message needs a Text or Blocks")
	}
	if len(m.Blocks) > maxBlocks {
		return fmt.Errorf("the Slack message has more than %d blocks", maxBlocks)
	}
	if err := checkLengths(m.Blocks); err != nil {
		return err
	}
	if _, err := channel.MarshalJSON(m); err != nil {
		return fmt.Errorf("encode the Slack message: %w", err)
	}
	return nil
}

func checkLengths(blocks []map[string]any) error {
	check := func(what string, v any, limit int) error {
		if object, ok := v.(map[string]any); ok {
			v = object["text"]
		}
		if s, _ := v.(string); utf8.RuneCountInString(s) > limit {
			return fmt.Errorf("the %s of the Slack message is longer than %d characters", what, limit)
		}
		return nil
	}
	markdown := 0
	for _, b := range blocks {
		if b["type"] == "markdown" {
			s, _ := b["text"].(string)
			if markdown += utf8.RuneCountInString(s); markdown > maxMarkdown {
				return fmt.Errorf("the markdown blocks of the Slack message are longer than %d characters together", maxMarkdown)
			}
			continue
		}
		limit := maxText
		if b["type"] == "header" {
			limit = maxHeader
		}
		errs := []error{check(fmt.Sprintf("text of a %v block", b["type"]), b["text"], limit)}
		elements, _ := b["elements"].([]any)
		for _, e := range elements {
			e, _ := e.(map[string]any)
			limit := maxText
			if e["type"] == "button" {
				limit = maxButton
			}
			errs = append(errs, check(fmt.Sprintf("text of a %v element", e["type"]), e["text"], limit), check("URL of a button", e["url"], maxText))
		}
		for _, err := range errs {
			if err != nil {
				return err
			}
		}
	}
	return nil
}
