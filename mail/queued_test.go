package mail_test

import (
	"context"
	"encoding/json/v2"
	"errors"
	"reflect"
	"testing"

	"github.com/go-origo/origo/mail"
	"github.com/go-origo/origo/mail/mailtest"
)

func TestQueued(t *testing.T) {
	sent := mailtest.New()
	err := run(t, func(c *mail.Config) { c.Transport = sent }, func(ctx context.Context) {
		if _, err := mail.To(mail.Addr("ada@example.com")).Queued(ctx, mail.Message{}); !errors.Is(err, mail.ErrInvalidMessage) && !errors.Is(err, mail.ErrMissingFrom) {
			t.Errorf("Queued of an empty message = %v", err)
		}
		q, err := mail.To(mail.NamedAddr("Ada", "ada@example.com")).Queued(ctx, mail.Message{
			From: mail.Addr("app@example.com"), Subject: "Hi", Text: "text", HTML: "<p>html</p>",
			Headers: map[string]string{"X-Kind": "welcome"}, Tags: []string{"a"}, Metadata: map[string]string{"k": "v"},
			Attachments: []mail.Attachment{mail.AttachBytes("a.bin", "application/octet-stream", []byte{0, 255})},
		})
		if err != nil {
			t.Error(err)
			return
		}
		if len(sent.Messages()) != 0 {
			t.Error("Queued sent the message")
		}
		// As the queue stores it.
		data, err := json.Marshal(q)
		var back mail.Queued
		if err == nil {
			err = json.Unmarshal(data, &back)
		}
		if err != nil || !reflect.DeepEqual(back, q) {
			t.Errorf("round trip = %+v, %v, want %+v", back, err, q)
		}
		if _, err := mail.Deliver(ctx, back); err != nil {
			t.Error(err)
		}
		if got := sent.Messages(); len(got) != 1 || !reflect.DeepEqual(got[0].Message, q.Message) {
			t.Errorf("sent %+v", got)
		}
	})
	if err != nil {
		t.Fatal(err)
	}
}
