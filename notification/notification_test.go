package notification_test

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/core"
	db "github.com/go-origo/origo/database"
	"github.com/go-origo/origo/database/schema"
	"github.com/go-origo/origo/mail"
	"github.com/go-origo/origo/mail/mailtest"
	"github.com/go-origo/origo/mail/resend"
	"github.com/go-origo/origo/notification"
	"github.com/go-origo/origo/notification/broadcast"
	"github.com/go-origo/origo/notification/inbox"
	"github.com/go-origo/origo/notification/slack"
	"github.com/go-origo/origo/notification/webhook"
	"github.com/go-origo/origo/web"
	"github.com/go-origo/origo/ws"
)

type user struct {
	ID    int
	Email string
	Slack string
	Hook  string
	Phone string
}

func (u user) MailAddress() mail.Address { return mail.NamedAddr("Somebody", u.Email) }
func (u user) SlackRoute() string        { return u.Slack }
func (u user) WebhookRoute() string      { return u.Hook }

// NotificationKey is on the pointer: a user sent by value has it too.
func (u *user) NotificationKey() string { return notification.Key("user", u.ID) }

var ana = &user{ID: 1, Email: "ana@example.com"}

// says is a notification with these messages, for a user of any type.
type says struct {
	m   notification.Messages
	err error
}

func (s says) Messages(context.Context, any) (notification.Messages, error) { return s.m, s.err }

var email = mail.Message{Subject: "Paid", Text: "Thanks"}

func mailed() says            { return says{m: notification.Messages{Mail: email}} }
func on(messages ...any) says { return says{m: notification.Messages{Channels: messages}} }

// paid is a notification as apps write it.
type paid struct{ Amount int }

func (n paid) Messages(_ context.Context, u *user) (notification.Messages, error) {
	text := fmt.Sprintf("Paid %d", n.Amount)
	return notification.Messages{
		Mail:     mail.Message{Subject: text, Text: "Hello " + u.Email},
		Channels: []any{slack.Message{Text: text}, broadcast.Message{Type: "invoice.paid", Data: map[string]int{"amount": n.Amount}}},
	}, nil
}

type setup struct {
	env       map[string]string
	configure func(*origo.Config, *notification.Config)
	routes    func(*core.App)
}

func options(s setup) origo.Options[core.App] {
	return origo.Options[core.App]{
		Env: origo.NewEnv(s.env),
		Configure: func(cfg *origo.Config, _ *origo.Env) {
			origo.Section[mail.Config](cfg).From = mail.Addr("app@example.com")
			c := origo.Section[notification.Config](cfg)
			c.Channels = []notification.Channel{inbox.Channel, slack.Channel, webhook.Channel, broadcast.Channel}
			if s.configure != nil {
				s.configure(cfg, c)
			}
		},
		Register: s.routes,
	}
}

// run calls f in a command of an app with o.
func run(t *testing.T, o origo.Options[core.App], f func(context.Context)) {
	t.Helper()
	var cmd *core.Command[core.NoInput, core.NoOutput]
	routes := o.Register
	o.Register = func(a *core.App) {
		if routes != nil {
			routes(a)
		}
		cmd = a.Command(func(ctx context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
			f(ctx)
			return core.NoOutput{}, nil
		})
	}
	app, err := origo.New(o)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = app.Close(context.Background()) }()
	if _, err := cmd.Call(t.Context(), core.NoInput{}); err != nil {
		t.Fatal(err)
	}
}

// fate returns what a worker does after err.
func fate(err error) string {
	e, ok := errors.AsType[*notification.Error](err)
	switch {
	case !ok:
		return fmt.Sprintf("%T", err)
	case e.Permanent() == errors.Is(err, notification.DeliveryFailed{}):
		return "DeliveryFailed is for a failure that is not permanent"
	case e.Permanent():
		return "give up"
	case e.RetryAfter() > 0:
		return "wait " + e.RetryAfter().String()
	}
	return "retry"
}

func TestSend(t *testing.T) {
	url, hits := receiver(t, 200, nil, "ok")
	o, sent := mailtest.Isolate(options(setup{env: private}))
	run(t, o, func(ctx context.Context) {
		bob := &user{ID: 2, Email: "bob@example.com", Slack: url}
		if err := notification.Send(ctx, paid{42}, ana, bob); err != nil {
			t.Error(err)
		}
		if err := notification.Send(ctx, paid{42}); err != nil { // no users
			t.Error(err)
		}
		if err := notification.Send[any](ctx, says{}, ana); err != nil { // opted out
			t.Error(err)
		}
		m := mailed()
		m.m.Mailer = "bulk"
		if err := notification.Send[any](ctx, m, *ana, notification.Route("mail", "ops@example.com")); !errors.Is(err, mail.ErrUnknownMailer) {
			t.Error(err)
		}
	})
	mailtest.AssertSentCount(t, sent, 2)
	m := sent.Messages()
	if !m[0].Message.HasTo("ana@example.com") || !m[1].Message.HasTo("bob@example.com") || m[1].Message.Subject != "Paid 42" || m[0].Message.ID == m[1].Message.ID {
		t.Errorf("messages = %+v", m)
	}
	// Ana has no Slack, and got the rest.
	if h := hits(); len(h) != 1 || h[0].body != `POST {"text":"Paid 42"}` {
		t.Errorf("slack = %+v", h)
	}
}

func TestMailer(t *testing.T) {
	o, sent := mailtest.Isolate(options(setup{configure: func(cfg *origo.Config, _ *notification.Config) {
		origo.Section[mail.Config](cfg).Mailers = map[string]mail.MailerConfig{"bulk": {Driver: mail.Log}}
	}}))
	run(t, o, func(ctx context.Context) {
		m := mailed()
		m.m.Mailer = "bulk"
		if err := notification.Send[any](ctx, m, ana); err != nil {
			t.Error(err)
		}
	})
	if m := sent.Messages(); len(m) != 1 || m[0].Mailer != "bulk" {
		t.Errorf("messages = %+v", m)
	}
}

// A user without an address is skipped, whether its type has the method or not.
func TestSkipsWithoutAddress(t *testing.T) {
	var log bytes.Buffer
	o, sent := mailtest.Isolate(options(setup{configure: func(_ *origo.Config, c *notification.Config) {
		c.Logger = slog.New(slog.NewTextHandler(&log, &slog.HandlerOptions{Level: slog.LevelDebug}))
	}}))
	n := on(slack.Message{Text: "x"}, webhook.Message{Payload: 1})
	n.m.Mail = email
	run(t, o, func(ctx context.Context) {
		for _, to := range []any{user{ID: 3}, "ana", 42, *ana} {
			if err := notification.Send[any](ctx, n, to); err != nil {
				t.Errorf("%v: %v", to, err)
			}
		}
	})
	mailtest.AssertSentCount(t, sent, 1)
	mailtest.AssertSentTo(t, sent, "ana@example.com")
	if s := log.String(); strings.Count(s, "has no address") != 11 || !strings.Contains(s, "recipient=user:3") {
		t.Errorf("log = %s", s)
	}
}

func hook(address any) notification.Recipient { return notification.Route("webhook", address) }

// Nothing is sent when one of the messages can't be built.
func TestNothingSentOnInvalid(t *testing.T) {
	errOwn := errors.New("no invoice")
	const public = "https://example.com"
	for name, c := range map[string]struct {
		to   any
		n    notification.Notification[any]
		want error
		text string
	}{
		"unknown message":   {ana, on(42), notification.ErrUnknownChannel, "no channel of the app sends a int: add its Channel to notification.Config.Channels (available: broadcast, inbox, mail, slack, webhook)"},
		"after an email":    {ana, says{m: notification.Messages{Mail: email, Channels: []any{42}}}, notification.ErrUnknownChannel, "notification notification_test.says to"},
		"nil message":       {ana, on(nil), notification.ErrUnknownChannel, ""},
		"unknown route":     {notification.Route("slak", public), on(slack.Message{Text: "x"}), notification.ErrUnknownChannel, `unknown channel "slak"`},
		"two messages":      {hook(public), on(webhook.Message{}, webhook.Message{}), notification.ErrInvalid, "two messages"},
		"Messages fails":    {ana, says{err: errOwn}, errOwn, "no invoice"},
		"unknown mailer":    {ana, says{m: notification.Messages{Mail: email, Mailer: "x"}}, mail.ErrUnknownMailer, "(mail)"},
		"invalid mail":      {ana, says{m: notification.Messages{Mail: mail.Message{}}}, notification.ErrInvalid, "(mail)"},
		"nil user":          {(*user)(nil), mailed(), notification.ErrInvalid, "a user is nil"},
		"nil notification":  {ana, nil, notification.ErrInvalid, "the notification is nil"},
		"nil pointer":       {ana, (*says)(nil), notification.ErrInvalid, "the notification is nil"},
		"bad mail route":    {notification.Route("mail", 1), mailed(), notification.ErrInvalid, "a int is not an address"},
		"nil mail route":    {notification.Route("mail", nil), mailed(), notification.ErrInvalid, "not an address"},
		"empty route":       {hook(""), on(webhook.Message{}), notification.ErrInvalid, "or is empty"},
		"no default":        {notification.Route("slack", notification.DefaultRoute), on(slack.Message{Text: "x"}), notification.ErrInvalid, "NOTIFICATION_SLACK_URL is not set"},
		"bad key":           {notification.Route("broadcast", "42"), on(broadcast.Message{Type: "x"}), notification.ErrInvalid, `such as "user:42"`},
		"no broadcast type": {ana, on(broadcast.Message{}), notification.ErrInvalid, "Type"},
		"no inbox type":     {ana, on(inbox.Message{}), notification.ErrInvalid, "Type"},
		"no database":       {ana, on(inbox.Message{Type: "x"}), db.ErrNotConfigured, "(inbox)"},
		"bad data":          {ana, on(broadcast.Message{Type: "x", Data: make(chan int)}), notification.ErrInvalid, "encode"},
		"http":              {hook("http://example.com/secret"), on(webhook.Message{}), notification.ErrInvalid, "must use https"},
		"credentials":       {hook("https://u:secret@example.com"), on(webhook.Message{}), notification.ErrInvalid, "must not contain credentials"},
		"other scheme":      {hook("file:///secret"), on(webhook.Message{}), notification.ErrInvalid, "it must be a URL"},
		"private address":   {hook("https://169.254.169.254/latest"), on(webhook.Message{}), notification.ErrInvalid, "not on a public address"},
		"bad header":        {hook(public), on(webhook.Message{Headers: map[string]string{"X": "secret\r\nY: 1"}}), notification.ErrInvalid, "invalid header"},
		"bad payload":       {hook(public), on(webhook.Message{Payload: make(chan int)}), notification.ErrInvalid, "encode"},
		"invalid JSON":      {hook(public), on(webhook.Message{Payload: jsontext.Value(`{"a":`)}), notification.ErrInvalid, "not valid JSON"},
		"empty slack":       {notification.Route("slack", public), on(slack.Message{}), notification.ErrInvalid, "needs a Text"},
	} {
		t.Run(name, func(t *testing.T) {
			var log bytes.Buffer
			o, sent := mailtest.Isolate(options(setup{configure: func(_ *origo.Config, c *notification.Config) {
				c.Logger = slog.New(slog.NewTextHandler(&log, nil))
			}}))
			run(t, o, func(ctx context.Context) {
				first := &user{ID: 9, Email: "first@example.com"}
				err := notification.Send[any](ctx, c.n, first, c.to)
				if !errors.Is(err, c.want) || !strings.Contains(err.Error(), c.text) || strings.Contains(err.Error(), "secret") {
					t.Errorf("error = %v", err)
				}
				e, ok := errors.AsType[*notification.SendError](err)
				if !ok || len(e.Sent) != 0 || len(e.Failed) == 0 {
					t.Errorf("error = %#v", err)
				}
			})
			mailtest.AssertNothingSent(t, sent)
			if log.Len() > 0 {
				t.Errorf("logged %s", &log)
			}
		})
	}
}

func TestPartialFailureAndEvents(t *testing.T) {
	url, _ := receiver(t, 200, nil, "")
	var got []string
	o, sent := mailtest.Isolate(options(setup{env: private, routes: func(a *core.App) {
		a.ON(notification.Sent).Command(func(_ context.Context, d notification.Delivery) (core.NoOutput, core.NoErrors) {
			got = append(got, "sent "+d.Notification+" "+d.Channel+" "+d.Recipient)
			return core.NoOutput{}, errors.New("a listener's error is only logged")
		})
		a.ON(notification.Failed).Command(func(_ context.Context, f notification.Failure) (core.NoOutput, core.NoErrors) {
			got = append(got, "failed "+f.Channel+" "+f.Error)
			return core.NoOutput{}, nil
		})
	}}))
	errDown := errors.New("smtp is down")
	sent.FailNext(errDown)
	run(t, o, func(ctx context.Context) {
		n := on(webhook.Message{})
		n.m.Mail = email
		err := notification.Send[any](ctx, n, any(&user{ID: 1, Email: "a@example.com", Hook: url}))
		e, ok := errors.AsType[*notification.SendError](err)
		if !ok || len(e.Sent) != 1 || e.Sent[0].Channel != "webhook" || len(e.Failed) != 1 || e.Failed[0].Channel != "mail" || e.Failed[0].Recipient != "user:1" || e.Failed[0].ID != e.Sent[0].ID {
			t.Errorf("error = %#v", err)
		}
		if !errors.Is(err, errDown) || !errors.Is(err, notification.ErrDelivery) || fate(err) != "retry" {
			t.Errorf("error = %v (%s)", err, fate(err))
		}
	})
	want := []string{`failed mail notification (mail) notification_test.says to "user:1": smtp is down`, "sent notification_test.says webhook user:1"}
	if !slices.Equal(got, want) {
		t.Errorf("events = %q, want %q", got, want)
	}
}

type hit struct {
	header http.Header
	body   string
}

// receiver answers with status, and records the requests.
func receiver(t *testing.T, status int, header map[string]string, body string) (url string, hits func() []hit) {
	var mu sync.Mutex
	var all []hit
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		all = append(all, hit{r.Header, r.Method + " " + string(b)})
		mu.Unlock()
		for k, v := range header {
			w.Header().Set(k, v)
		}
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	return srv.URL + "/token", func() []hit { mu.Lock(); defer mu.Unlock(); return slices.Clone(all) }
}

var private = map[string]string{"NOTIFICATION_ALLOW_PRIVATE": "true", "NOTIFICATION_TIMEOUT": "1s"}

func TestWebhookAndSlack(t *testing.T) {
	url, hits := receiver(t, 200, nil, "ok")
	env := map[string]string{"NOTIFICATION_SLACK_URL": url, "NOTIFICATION_ALLOW_PRIVATE": "true"}
	run(t, options(setup{env: env}), func(ctx context.Context) {
		msg := slack.Message{Text: "Paid"}.Header("Paid").Section(slack.Escape("<!channel> & co")).Divider().Context("today").Button("Open", "https://example.com")
		n := on(webhook.Message{Payload: map[string]int{"amount": 7}, Headers: map[string]string{"X-Event": "paid"}}, msg)
		if err := notification.Send[any](ctx, n, any(hook("https://replaced.example.com").Route("webhook", url).Route("slack", notification.DefaultRoute))); err != nil {
			t.Error(err)
		}
	})
	got := hits()
	if len(got) != 2 {
		t.Fatalf("%d requests", len(got))
	}
	if h := got[0]; h.body != `POST {"amount":7}` || h.header.Get("X-Event") != "paid" || h.header.Get("Content-Type") != "application/json" || h.header.Get("Idempotency-Key") == "" {
		t.Errorf("webhook = %+v", h)
	}
	if b := got[1].body; !strings.Contains(b, `"text":"Paid"`) || !strings.Contains(b, "&lt;!channel&gt; &amp; co") || strings.Count(b, `"type":"actions"`) != 1 {
		t.Errorf("slack = %s", b)
	}
}

// A body that the app signed arrives as it was.
func TestWebhookBodyIsPostedUntouched(t *testing.T) {
	const body = `{ "invoice_id": 1, "amount": 4.20, "name": "\u00e9" }`
	url, hits := receiver(t, 200, nil, "")
	run(t, options(setup{env: private}), func(ctx context.Context) {
		if err := notification.Send[any](ctx, on(webhook.Message{Payload: jsontext.Value(body)}), hook(url)); err != nil {
			t.Error(err)
		}
	})
	if h := hits(); len(h) != 1 || h[0].body != "POST "+body {
		t.Errorf("requests = %v", h)
	}
}

func TestSlackMessageIsImmutable(t *testing.T) {
	base := slack.Message{Text: "x"}.Divider().Divider().Divider()
	a, b := base.Header("a"), base.Header("b")
	if len(base.Blocks) != 3 || a.Blocks[3]["text"].(map[string]any)["text"] != "a" || b.Blocks[3]["text"].(map[string]any)["text"] != "b" {
		t.Errorf("a = %v, b = %v", a, b)
	}
}

func TestSlackTextLimits(t *testing.T) {
	type message = slack.Message
	markdown := func(texts ...string) (m message) {
		for _, text := range texts {
			m.Blocks = append(m.Blocks, map[string]any{"type": "markdown", "text": text})
		}
		return m
	}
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
		if err := c.build(strings.Repeat("é", c.limit)).Validate(t.Context()); err != nil {
			t.Errorf("%s of %d characters: %v", name, c.limit, err)
		}
		if err := c.build(strings.Repeat("é", c.limit+1)).Validate(t.Context()); err == nil {
			t.Errorf("%s of %d characters is accepted", name, c.limit+1)
		}
	}
	m := message{}
	for range 51 {
		m = m.Divider()
	}
	if err := m.Validate(t.Context()); err == nil {
		t.Error("51 blocks are accepted")
	}
}

func TestHTTPFailures(t *testing.T) {
	now := time.Date(2030, 6, 15, 12, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		status int
		header map[string]string
		is     error
		fate   string
	}{
		{500, nil, notification.ErrDelivery, "retry"},
		{408, nil, notification.ErrDelivery, "retry"},
		{409, nil, notification.ErrDelivery, "retry"},
		{404, nil, notification.ErrRejected, "give up"},
		{302, map[string]string{"Location": "/other"}, notification.ErrRejected, "give up"},
		{429, map[string]string{"Retry-After": "30"}, notification.ErrRateLimited, "wait 30s"},
		{429, map[string]string{"Retry-After": " 12 "}, notification.ErrRateLimited, "wait 12s"},
		{429, map[string]string{"Retry-After": now.Add(45 * time.Second).Format(http.TimeFormat)}, notification.ErrRateLimited, "wait 45s"},
		{429, map[string]string{"Retry-After": "999999999"}, notification.ErrRateLimited, "wait 24h0m0s"},
		{429, map[string]string{"Retry-After": "99999999999999999999999999"}, notification.ErrRateLimited, "wait 24h0m0s"},
		{429, map[string]string{"Retry-After": "-5"}, notification.ErrRateLimited, "retry"},
		{429, nil, notification.ErrRateLimited, "retry"},
	} {
		url, hits := receiver(t, c.status, c.header, "no_service\n")
		o := options(setup{env: private})
		o.Clock = func() time.Time { return now }
		run(t, o, func(ctx context.Context) {
			err := notification.Send[any](ctx, on(slack.Message{Text: "x"}), notification.Route("slack", url))
			if !errors.Is(err, c.is) || !errors.Is(err, notification.ErrDelivery) || fate(err) != c.fate || !strings.Contains(err.Error(), `"no_service\n"`) {
				t.Errorf("%d %v: %v (%s)", c.status, c.header, err, fate(err))
			}
		})
		if len(hits()) != 1 {
			t.Errorf("%d: %d requests", c.status, len(hits()))
		}
	}
}

func TestHTTPErrorsHideTheURL(t *testing.T) {
	block := make(chan struct{})
	slow := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-block }))
	defer slow.Close()
	defer close(block)
	env := map[string]string{"NOTIFICATION_ALLOW_PRIVATE": "true", "NOTIFICATION_TIMEOUT": "50ms"}
	run(t, options(setup{env: env}), func(ctx context.Context) {
		err := notification.Send[any](ctx, on(webhook.Message{}), hook(slow.URL+"/secret"))
		if !errors.Is(err, context.DeadlineExceeded) || fate(err) != "retry" || strings.Contains(err.Error(), "secret") {
			t.Errorf("error = %v", err)
		}
	})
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
	run(t, options(setup{env: private}), func(ctx context.Context) {
		done := make(chan error, 1)
		go func() { done <- notification.Send[any](ctx, on(webhook.Message{}), hook(srv.URL)) }()
		select {
		case err := <-done:
			if !errors.Is(err, notification.ErrDelivery) {
				t.Errorf("Send = %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Error("Send still waits after 5s, with a timeout of 1s")
		}
	})
}

func TestPrivateAddressesAreRefused(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("reached") }))
	defer srv.Close()
	run(t, options(setup{}), func(ctx context.Context) {
		// localhost is found out only when it connects.
		for _, url := range []string{srv.URL, strings.Replace(srv.URL, "127.0.0.1", "localhost", 1), "https://169.254.169.254/", "https://[::ffff:10.0.0.1]/", "https://0.0.0.0/", "https://100.64.0.1", "https://[64:ff9b::a00:1]"} {
			err := notification.Send[any](ctx, on(webhook.Message{}), hook(url))
			if !errors.Is(err, notification.ErrInvalid) || fate(err) != "give up" || !strings.Contains(err.Error(), "not on a public address") {
				t.Errorf("%s: %v", url, err)
			}
		}
	})
}

type failingMail struct{ err error }

func (f failingMail) Send(context.Context, mail.Message) error { return f.err }

// What origo/mail knows of a failure decides what a worker does.
func TestMailFailures(t *testing.T) {
	failure := func(cause error, wait time.Duration) mail.Transport {
		return failingMail{&mail.Error{Kind: mail.ErrDelivery, Op: "send", Err: cause, Wait: wait}}
	}
	rejects, down := failure(mail.ErrRejected, 0), failure(errors.New("connection refused"), 0)
	for name, c := range map[string]struct {
		mailers  [2]mail.Transport // nil is a failover of the two inner ones
		inner    [2]mail.Transport
		want     string
		contains error
	}{
		"rejected":                 {[2]mail.Transport{rejects, rejects}, [2]mail.Transport{}, "give up", mail.ErrRejected},
		"one is down":              {[2]mail.Transport{rejects, down}, [2]mail.Transport{}, "retry", mail.ErrRejected},
		"one inner mailer is down": {[2]mail.Transport{nil, rejects}, [2]mail.Transport{rejects, down}, "retry", mail.ErrRejected},
		"all inner ones refuse":    {[2]mail.Transport{nil, rejects}, [2]mail.Transport{rejects, rejects}, "give up", mail.ErrRejected},
		"rate limited":             {[2]mail.Transport{failure(mail.ErrRateLimited, 7*time.Second), rejects}, [2]mail.Transport{}, "wait 7s", mail.ErrRateLimited},
	} {
		o := options(setup{configure: func(cfg *origo.Config, _ *notification.Config) {
			m := origo.Section[mail.Config](cfg)
			m.Driver, m.Failover, m.Mailers = mail.Failover, []string{"a", "b"}, map[string]mail.MailerConfig{}
			for i, tr := range c.mailers {
				mc := mail.MailerConfig{Transport: tr}
				if tr == nil {
					mc = mail.MailerConfig{Driver: mail.Failover, Failover: []string{"c", "d"}}
				}
				m.Mailers[string(rune('a'+i))] = mc
			}
			if c.inner[0] != nil {
				m.Mailers["c"], m.Mailers["d"] = mail.MailerConfig{Transport: c.inner[0]}, mail.MailerConfig{Transport: c.inner[1]}
			}
		}})
		run(t, o, func(ctx context.Context) {
			err := notification.Send[any](ctx, mailed(), ana)
			if fate(err) != c.want || !errors.Is(err, c.contains) || !errors.Is(err, notification.ErrDelivery) {
				t.Errorf("%s: %s, want %s (%v)", name, fate(err), c.want, err)
			}
		})
	}
}

// The ID of the delivery is that of the email, unless the app gives it one.
func TestMailHasAnIdempotencyKey(t *testing.T) {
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
	var ids []string
	o := options(setup{
		configure: func(cfg *origo.Config, _ *notification.Config) { origo.Section[mail.Config](cfg).Transport = tr },
		routes: func(a *core.App) {
			a.ON(notification.Sent).Command(func(_ context.Context, d notification.Delivery) (core.NoOutput, core.NoErrors) {
				ids = append(ids, d.ID)
				return core.NoOutput{}, nil
			})
		},
	})
	own := mailed()
	own.m.Mail = mail.Message{ID: "own", Text: "x"}
	run(t, o, func(ctx context.Context) {
		if err := errors.Join(notification.Send[any](ctx, mailed(), ana), notification.Send[any](ctx, own, ana)); err != nil {
			t.Error(err)
		}
	})
	if len(keys) != 2 || keys[0] != ids[0] || keys[1] != "own" {
		t.Errorf("keys = %q, IDs = %q", keys, ids)
	}
}

type text string

func (t text) Validate(ctx context.Context) error {
	if t == "" || notification.DeliveryOf(ctx).Channel != "sms" {
		return errors.New("the text is empty")
	}
	return nil
}

// sms is a channel of the app.
func sms(send func(ctx context.Context, to string, m text) error) notification.Channel {
	return notification.NewChannel("sms", func(u *user) string { return u.Phone }, send)
}

func with(channels ...notification.Channel) func(*origo.Config, *notification.Config) {
	return func(_ *origo.Config, c *notification.Config) { c.Channels = append(c.Channels, channels...) }
}

func TestNewChannel(t *testing.T) {
	var out []string
	c := sms(func(ctx context.Context, to string, m text) error {
		out = append(out, to+": "+string(m)+" for "+notification.DeliveryOf(ctx).Recipient)
		return nil
	})
	if c.Name() != "sms" {
		t.Errorf("Name = %q", c.Name())
	}
	run(t, options(setup{configure: with(c)}), func(ctx context.Context) {
		bob := user{ID: 2, Phone: "+39 2"}
		if err := notification.Send[any](ctx, on(text("hi")), ana, &bob, bob, notification.Route("sms", "+39 3")); err != nil {
			t.Error(err)
		}
		if err := notification.Send[any](ctx, on(text("")), bob); !errors.Is(err, notification.ErrInvalid) {
			t.Errorf("Validate = %v", err)
		}
		if d := notification.DeliveryOf(ctx); d != (notification.Delivery{}) {
			t.Errorf("DeliveryOf outside a channel = %+v", d)
		}
	})
	if want := []string{"+39 2: hi for user:2", "+39 2: hi for user:2", "+39 3: hi for "}; !slices.Equal(out, want) {
		t.Errorf("sent %q, want %q", out, want)
	}
}

type provider struct {
	permanent bool
	wait      time.Duration
}

func (provider) Error() string               { return "provider" }
func (p provider) Permanent() bool           { return p.permanent }
func (p provider) RetryAfter() time.Duration { return p.wait }

func TestChannelErrors(t *testing.T) {
	down := errors.New("down")
	limited := &notification.Error{Kind: notification.ErrRateLimited, Wait: 5 * time.Second}
	for name, c := range map[string]struct {
		err  error
		want string
	}{
		"any":                         {down, "retry"},
		"limited":                     {limited, "wait 5s"},
		"wrapped":                     {fmt.Errorf("sms: %w", limited), "wait 5s"},
		"joined":                      {errors.Join(errors.New("sms"), limited), "wait 5s"},
		"limited without wait":        {&notification.Error{Kind: notification.ErrRateLimited}, "retry"},
		"wait without a kind":         {&notification.Error{Wait: time.Second}, "wait 1s"},
		"rejected":                    {&notification.Error{Kind: notification.ErrRejected}, "give up"},
		"wraps ErrRejected":           {fmt.Errorf("%w: %w", notification.ErrRejected, down), "give up"},
		"provider gives up":           {fmt.Errorf("sms: %w", provider{permanent: true}), "give up"},
		"provider waits":              {provider{wait: time.Minute}, "wait 1m0s"},
		"one of two providers is out": {errors.Join(provider{permanent: true}, down), "retry"},
	} {
		channel := sms(func(context.Context, string, text) error { return c.err })
		run(t, options(setup{configure: with(channel)}), func(ctx context.Context) {
			err := notification.Send[any](ctx, on(text("x")), notification.Route("sms", "1"))
			if fate(err) != c.want || !errors.Is(err, notification.ErrDelivery) {
				t.Errorf("%s: %s, want %s (%v)", name, fate(err), c.want, err)
			}
		})
	}
}

type later struct{ says }

func (later) ShouldQueue() bool { return true }

// Without a queue, a notification with ShouldQueue is sent at once.
func TestShouldQueueWithoutAQueue(t *testing.T) {
	o, sent := mailtest.Isolate(options(setup{}))
	run(t, o, func(ctx context.Context) {
		errDown := errors.New("down")
		sent.FailNext(errDown)
		if err := notification.Send[any](ctx, later{mailed()}, ana); !errors.Is(err, errDown) {
			t.Errorf("Send = %v", err)
		}
		if err := notification.Send[any](ctx, later{mailed()}, ana); err != nil {
			t.Error(err)
		}
	})
	mailtest.AssertSentCount(t, sent, 1)
}

func TestConfigErrors(t *testing.T) {
	ok := func(context.Context, string, text) error { return nil }
	for want, s := range map[string]setup{
		"NOTIFICATION_SLACK_URL: the URL must use https":            {env: map[string]string{"NOTIFICATION_SLACK_URL": "http://secret"}},
		"NOTIFICATION_WEBHOOK_URL: the URL must not contain":        {env: map[string]string{"NOTIFICATION_WEBHOOK_URL": "https://a:secret@b"}},
		"NOTIFICATION_WEBHOOK_URL: the host is not on a public":     {env: map[string]string{"NOTIFICATION_WEBHOOK_URL": "https://127.0.0.1/secret"}},
		"NOTIFICATION_SLACK_URL: it must be a URL":                  {env: map[string]string{"NOTIFICATION_SLACK_URL": "https://secret host"}},
		"NOTIFICATION_TIMEOUT must not be negative":                 {env: map[string]string{"NOTIFICATION_TIMEOUT": "-1s"}},
		"the name of a channel must be":                             {configure: with(notification.NewChannel("SMS secret", func(any) string { return "" }, ok))},
		`channel "sms" has a nil function`:                          {configure: with(sms(nil))},
		`two channels have the name "slack"`:                        {configure: with(notification.NewChannel("slack", func(any) string { return "" }, ok))},
		`two channels have the name "mail"`:                         {configure: with(notification.NewChannel("mail", func(any) string { return "" }, ok))},
		`channels "sms" and "x" both send a notification_test.text`: {configure: with(sms(ok), notification.NewChannel("x", func(any) string { return "" }, ok))},
		"must have a type of their own": {configure: with(notification.NewChannel("x", func(any) string { return "" },
			func(context.Context, string, any) error { return nil }))},
		"the name of a channel": {configure: with(notification.Channel{})},
	} {
		_, err := origo.New(options(s))
		if err == nil || !strings.Contains(err.Error(), want) || strings.Contains(err.Error(), "secret") {
			t.Errorf("New = %v, want %q", err, want)
		}
	}
}

func TestDeployAndAbout(t *testing.T) {
	builtin := func(env map[string]string, args ...string) string {
		t.Helper()
		var out bytes.Buffer
		o := options(setup{env: env, configure: with(sms(func(context.Context, string, text) error { return nil }))})
		origo.Builtin(o, args, &out, &out)
		return out.String()
	}
	out := builtin(map[string]string{"NOTIFICATION_SLACK_URL": "http://hooks.example.com/secret", "NOTIFICATION_WEBHOOK_URL": "https://10.0.0.1/secret", "NOTIFICATION_ALLOW_PRIVATE": "true"}, "deploy:check")
	for _, want := range []string{"NOTIFICATION_ALLOW_PRIVATE is true", "NOTIFICATION_SLACK_URL is not an https URL", "NOTIFICATION_WEBHOOK_URL points to a non-public address"} {
		if !strings.Contains(out, want) {
			t.Errorf("deploy:check lacks %q: %s", want, out)
		}
	}
	if strings.Contains(out, "secret") || strings.Contains(builtin(nil, "deploy:check"), "NOTIFICATION_") {
		t.Errorf("deploy:check = %s", out)
	}
	if out := builtin(nil, "about"); !strings.Contains(out, "channels broadcast, inbox, mail, slack, sms, webhook") {
		t.Errorf("about = %s", out)
	}
}

func TestConcurrentSends(t *testing.T) {
	url, hits := receiver(t, 200, nil, "")
	o, sent := mailtest.Isolate(options(setup{env: private}))
	run(t, o, func(ctx context.Context) {
		n := on(webhook.Message{})
		n.m.Mail = email
		var wg sync.WaitGroup
		for range 50 {
			wg.Go(func() {
				if err := notification.Send[any](ctx, n, ana, hook(url)); err != nil {
					t.Error(err)
				}
			})
		}
		wg.Wait()
	})
	mailtest.AssertSentCount(t, sent, 50)
	if len(hits()) != 50 {
		t.Errorf("%d requests", len(hits()))
	}
}

func TestOutsideAnApp(t *testing.T) {
	if err := notification.Send(t.Context(), paid{}, ana); err == nil {
		t.Error("Send worked without an app")
	}
}

func TestTableSQL(t *testing.T) {
	for _, d := range []db.Dialect{db.Postgres, db.SQLite} {
		sql, err := schema.SQLFor(d, "notifications", inbox.Table)
		if err != nil || len(sql) != 3 {
			t.Errorf("SQL = %q, %v", sql, err)
		}
	}
}

func TestErrorIdentity(t *testing.T) {
	want := &notification.Error{Kind: notification.ErrRejected}
	o := options(setup{configure: with(sms(func(context.Context, string, text) error { return want }))})
	run(t, o, func(ctx context.Context) {
		err := notification.Send[any](ctx, on(text("x")), notification.Route("sms", "1"))
		if _, ok := err.(*notification.SendError); !ok || !errors.Is(err, notification.ErrRejected) {
			t.Errorf("Send = %#v", err)
		}
	})
}

// Clients follow their own notifications with a subscription of the app.
func TestBroadcastReachesTheBroker(t *testing.T) {
	broker := core.NewMemoryBroker()
	var got []string
	stop, err := broker.Subscribe(t.Context(), "notification.broadcast/user:1", func(data []byte) { got = append(got, string(data)) })
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	o, _ := mailtest.Isolate(options(setup{routes: func(a *core.App) {
		a.WS("notifications").Subscribe(broadcast.Event, func(context.Context, core.NoInput) (string, core.NoErrors) { return "user:1", nil })
	}}))
	o.Config = origo.Config{Broker: broker, Channels: []core.Channel{web.New(web.Config{}), ws.New(ws.Config{})}, Clock: func() time.Time { return time.Unix(0, 0).UTC() }}
	run(t, o, func(ctx context.Context) {
		if err := notification.Send(ctx, paid{3}, ana, &user{ID: 2}); err != nil {
			t.Error(err)
		}
	})
	if len(got) != 1 || !strings.Contains(got[0], `"type":"invoice.paid","data":{"amount":3},"created_at":"1970-01-01T00:00:00Z"`) {
		t.Errorf("published %q", got)
	}
}
