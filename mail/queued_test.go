package mail_test

import (
	"context"
	"encoding/json/v2"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/channel"
	"github.com/go-origo/origo/internal/commit"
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
		if q.Message.ID != "" {
			t.Errorf("Queued set the ID %q, which a worker of an older release refuses", q.Message.ID)
		}
		got := sent.Messages()
		if len(got) != 1 || got[0].Message.ID == "" {
			t.Fatalf("sent %+v, want one message with an ID", got)
		}
		q.Message.ID = got[0].Message.ID
		if !reflect.DeepEqual(got[0].Message, q.Message) {
			t.Errorf("sent %+v", got)
		}
	})
	if err != nil {
		t.Fatal(err)
	}
}

// transaction stands for db.Transaction, which mail does not import.
type transaction struct{ deferred []func(context.Context) error }

func (x *transaction) Defer(_ context.Context, fn func(context.Context) error) error {
	x.deferred = append(x.deferred, fn)
	return nil
}

// queued is a message that asks for the queue.
type queued struct{ mail.Message }

func (queued) ShouldQueue() bool { return true }

func TestQueueWithoutTheQueueChannel(t *testing.T) {
	var sent []mail.Message
	failure := errors.New("down")
	down := false
	transport := transportFunc(func(_ context.Context, m mail.Message) error {
		if down {
			return failure
		}
		sent = append(sent, m)
		return nil
	})
	err := run(t, func(c *mail.Config) { c.Transport = transport }, func(ctx context.Context) {
		if err := mail.Send(ctx, queued{}); !errors.Is(err, mail.ErrMissingFrom) {
			t.Errorf("Send of an invalid message = %v", err)
		}
		if err := mail.Send(ctx, queued{valid()}); err != nil || len(sent) != 1 {
			t.Fatalf("Send = %v, sent %d, want 1 at once", err, len(sent))
		}
		if id, err := uuid.Parse(sent[0].ID); err != nil || id[6]>>4 != 7 {
			t.Errorf("ID = %q, want a UUIDv7", sent[0].ID)
		}

		tx := &transaction{}
		if err := mail.To(mail.Addr("b@example.com")).Delay(time.Hour).Send(commit.With(ctx, tx), queued{valid()}); err != nil || len(sent) != 1 {
			t.Fatalf("Send in a transaction = %v, sent %d before the commit", err, len(sent)-1)
		}
		for _, fn := range tx.deferred {
			if err := fn(ctx); err != nil {
				t.Error(err)
			}
		}
		if len(sent) != 2 || !sent[1].HasTo("b@example.com") || sent[1].ID == sent[0].ID {
			t.Errorf("after the commit sent %+v", sent)
		}

		if err := mail.SendNow(commit.With(ctx, &transaction{}), queued{valid()}); err != nil || len(sent) != 3 {
			t.Errorf("SendNow in a transaction = %v, sent %d", err, len(sent))
		}

		down = true
		if err := mail.Send(ctx, queued{valid()}); !errors.Is(err, failure) {
			t.Errorf("Send with the provider down = %v", err)
		}
	})
	if err != nil {
		t.Fatal(err)
	}
}

// oldQueue is the queue channel of an origo/queue that does not know internal/job.
type oldQueue struct{}

func (oldQueue) Name() string                          { return "queue" }
func (oldQueue) Attach(channel.Key, *core.Built) error { return nil }

func TestQueueWithAnOldQueueModule(t *testing.T) {
	_, err := origo.New(origo.Options[core.App]{
		Env: origo.NewEnv(nil), Config: origo.Config{Channels: []core.Channel{oldQueue{}}},
	})
	if err == nil || !strings.Contains(err.Error(), "mail.deliver") || !strings.Contains(err.Error(), "update github.com/go-origo/origo/queue") {
		t.Errorf("New = %v, want an error, since Send would send inline", err)
	}
}

func TestQueueIsRecordedAfterTheCommit(t *testing.T) {
	sent := mailtest.New()
	err := run(t, func(c *mail.Config) { c.Transport = sent }, func(ctx context.Context) {
		tx := &transaction{}
		if err := mail.Send(commit.With(ctx, tx), queued{valid()}); err != nil {
			t.Error(err)
		}
		mailtest.AssertNothingSent(t, sent)
		for _, fn := range tx.deferred {
			if err := fn(ctx); err != nil {
				t.Error(err)
			}
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	mailtest.AssertQueuedCount(t, sent, 1)
	mailtest.AssertSentCount(t, sent, 0)

	sent = mailtest.New()
	to := mail.To(mail.Addr("b@example.com"))
	err = run(t, func(c *mail.Config) { c.Transport = sent }, func(ctx context.Context) {
		if err := errors.Join(to.Delay(time.Hour).Send(ctx, valid()), to.Delay(time.Hour).SendNow(ctx, queued{valid()}), to.Send(ctx, valid())); err != nil {
			t.Error(err)
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	mailtest.AssertQueuedCount(t, sent, 1) // Delay queues a message without ShouldQueue
	mailtest.AssertSentCount(t, sent, 2)
}
