package notifications_test

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/mail"
	"github.com/go-origo/origo/mail/resend"
	"github.com/go-origo/origo/notifications"
)

type signed struct{ body string }

func (signed) Type() string                      { return "signed" }
func (signed) Via(context.Context, any) []string { return []string{notifications.ChannelWebhook} }
func (s signed) ToWebhook(context.Context, any) (notifications.WebhookMessage, error) {
	return notifications.WebhookMessage{Payload: jsontext.Value(s.body)}, nil
}

// A body that the app signed arrives as it was, sent at once or from a queue.
func TestWebhookBodyIsPostedUntouched(t *testing.T) {
	const body = `{ "invoice_id": 1, "amount": 4.20, "name": "\u00e9" }`
	url, hits := receiver(t, 200, nil, "")
	run(t, options(setup{env: insecure}), func(ctx context.Context) {
		to := notifications.Route(notifications.ChannelWebhook, url)
		if err := to.Send(ctx, signed{body}); err != nil {
			t.Error(err)
		}
		jobs, err := to.Queued(ctx, signed{body})
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(jobs[0].Message), "invoice_id") {
			t.Errorf("the queue could reorder the keys of %s", jobs[0].Message)
		}
		if _, err := notifications.Deliver(ctx, roundTrip(t, jobs)[0]); err != nil {
			t.Error(err)
		}
		if err := to.Send(ctx, signed{`{"a":`}); !errors.Is(err, notifications.ErrInvalid) {
			t.Errorf("invalid JSON = %v", err)
		}
	})
	got := hits()
	if len(got) != 2 {
		t.Fatalf("%d requests", len(got))
	}
	for _, h := range got {
		if h.body != "POST "+body {
			t.Errorf("body = %s", h.body)
		}
	}
}

// A receiver that switches protocols keeps the connection open: the timeout still holds.
func TestSwitchingProtocolsDoesNotHang(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		c, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer func() { _ = c.Close() }()
		_, _ = c.Write([]byte("HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: x\r\n\r\n"))
		<-release
	}))
	defer srv.Close()
	defer close(release)
	run(t, options(setup{env: insecure}), func(ctx context.Context) {
		done := make(chan error, 1)
		go func() { done <- notifications.Route(notifications.ChannelWebhook, srv.URL).Send(ctx, signed{`{}`}) }()
		select {
		case err := <-done:
			if !errors.Is(err, notifications.ErrRejected) {
				t.Errorf("Send = %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Error("Send still waits after 5s, with a timeout of 1s")
		}
	})
}

func TestSlackTextLimits(t *testing.T) {
	type message = notifications.SlackMessage
	markdown := func(texts ...string) (m message) {
		for _, text := range texts {
			m.Blocks = append(m.Blocks, map[string]any{"type": "markdown", "text": text})
		}
		return m
	}
	run(t, options(setup{env: insecure}), func(ctx context.Context) {
		for name, c := range map[string]struct {
			limit int
			build func(text string) message
		}{
			"header":   {150, message{}.Header},
			"section":  {3000, message{}.Section},
			"context":  {3000, message{}.Context},
			"button":   {75, func(s string) message { return message{}.Button(s, "https://example.com") }},
			"url":      {3000, func(s string) message { return message{}.Button("Open", s) }},
			"markdown": {12000, func(s string) message { return markdown(s) }},
			// Slack counts the markdown blocks of a message together.
			"two markdown blocks": {12000, func(s string) message { return markdown(s[:len("é")*7000], s[len("é")*7000:]) }},
		} {
			for extra, want := range []error{nil, notifications.ErrInvalid} {
				m := c.build(strings.Repeat("é", c.limit+extra))
				_, err := notifications.Route("slack", "https://hooks.example.com/x").Queued(ctx, paid{slack: &m})
				if !errors.Is(err, want) {
					t.Errorf("%s of %d characters: %v", name, c.limit+extra, err)
				}
			}
		}
	})
}

func TestNestedFailoverStaysRetryable(t *testing.T) {
	failover := func(errs ...error) error {
		for i, err := range errs {
			errs[i] = &mail.Error{Kind: mail.ErrDelivery, Mailer: "m", Op: "send", Err: err}
		}
		return &mail.Error{Kind: mail.ErrDelivery, Mailer: mail.Failover, Op: "send", Err: errors.Join(errs...)}
	}
	down := errors.New("connection refused")
	for name, c := range map[string]struct {
		err  error
		want string
	}{
		"one inner mailer is down": {failover(failover(mail.ErrRejected, down), mail.ErrRejected), "unavailable"},
		"all refuse":               {failover(failover(mail.ErrRejected, mail.ErrRejected), mail.ErrRejected), "invalid"},
	} {
		o := options(setup{configure: func(cfg *origo.Config, _ *notifications.Config) {
			origo.Section[mail.Config](cfg).Transport = failingMailTransport{c.err}
		}})
		run(t, o, func(ctx context.Context) {
			err := notifications.Send(ctx, ana, paid{via: []string{"mail"}, Amount: 1})
			if got := category(err); got != c.want {
				t.Errorf("%s: %s, want %s (%v)", name, got, c.want, err)
			}
		})
	}
}

// failing is a channel of the app that fails with err.
type failing struct{ err error }

func (f failing) Send(context.Context, any, notifications.Notification) error { return f.err }

func TestCustomChannelErrorKinds(t *testing.T) {
	limited := &notifications.Error{Kind: notifications.ErrRateLimited, RetryAfter: 5 * time.Second}
	for name, c := range map[string]struct {
		err  error
		want string
	}{
		"limited":              {limited, "limited"},
		"wrapped":              {errors.Join(errors.New("sms"), limited), "limited"},
		"limited without wait": {&notifications.Error{Kind: notifications.ErrRateLimited}, "unavailable"},
		"rejected":             {&notifications.Error{Kind: notifications.ErrRejected}, "invalid"},
	} {
		run(t, options(setup{configure: channels("sms", failing{c.err})}), func(ctx context.Context) {
			err := notifications.Route("sms", "1").Send(ctx, code{})
			if got := category(err); got != c.want || !errors.Is(err, notifications.ErrDelivery) {
				t.Errorf("%s: %s, want %s (%v)", name, got, c.want, err)
			}
		})
	}
}

// Every try of a job sends the same key to Resend.
func TestQueuedMailHasAnIdempotencyKey(t *testing.T) {
	var keys []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		keys = append(keys, r.Header.Get("Idempotency-Key"))
		_, _ = w.Write([]byte(`{"id":"1"}`))
	}))
	defer srv.Close()
	tr, err := resend.NewTransport("re_test", resend.WithBaseURL(srv.URL))
	if err != nil {
		t.Fatal(err)
	}
	o := options(setup{configure: func(cfg *origo.Config, _ *notifications.Config) {
		origo.Section[mail.Config](cfg).Transport = tr
	}})
	run(t, o, func(ctx context.Context) {
		jobs, err := notifications.To(ana).Via("mail").Queued(ctx, paid{Amount: 1})
		if err != nil {
			t.Fatal(err)
		}
		for range 2 {
			if _, err := notifications.Deliver(ctx, jobs[0]); err != nil {
				t.Error(err)
			}
		}
		if err := notifications.To(ana).Via("mail").Send(resend.WithIdempotencyKey(ctx, "own"), paid{Amount: 1}); err != nil {
			t.Error(err)
		}
		if len(keys) != 3 || keys[0] != jobs[0].ID || keys[1] != keys[0] || keys[2] != "own" {
			t.Errorf("keys = %q", keys)
		}
	})
}
