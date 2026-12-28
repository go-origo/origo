package notifications_test

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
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
	"github.com/go-origo/origo/notifications"
	"github.com/go-origo/origo/notifications/notificationtest"
	origotest "github.com/go-origo/origo/testing"
	"github.com/go-origo/origo/web"
	"github.com/go-origo/origo/ws"
)

// paid is a notification for every channel.
type paid struct {
	via    []string
	Amount int
	slack  *notifications.SlackMessage
	hook   *notifications.WebhookMessage
	mail   error
	mailer string
}

func (paid) Type() string                        { return "invoice.paid" }
func (p paid) Via(context.Context, any) []string { return p.via }
func (p paid) Mailer() string                    { return p.mailer }
func (p paid) ToMail(context.Context, any) (mail.Mailable, error) {
	return mail.Message{Subject: "Paid", Text: "Thanks"}, p.mail
}
func (p paid) ToDatabase(context.Context, any) (any, error) {
	return map[string]int{"amount": p.Amount}, nil
}
func (p paid) ToBroadcast(context.Context, any) (any, error) {
	return map[string]int{"amount": p.Amount}, nil
}
func (p paid) ToSlack(context.Context, any) (notifications.SlackMessage, error) {
	if p.slack != nil {
		return *p.slack, nil
	}
	return notifications.SlackMessage{Text: "paid"}, nil
}
func (p paid) ToWebhook(context.Context, any) (notifications.WebhookMessage, error) {
	if p.hook != nil {
		return *p.hook, nil
	}
	return notifications.WebhookMessage{Payload: map[string]int{"amount": p.Amount}, Headers: map[string]string{"X-Event": "paid"}}, nil
}
func (p paid) ToLog(context.Context, any) map[string]any { return map[string]any{"amount": p.Amount} }

// bare supports no channel but the log.
type bare struct{}

func (bare) Type() string                      { return "bare" }
func (bare) Via(context.Context, any) []string { return []string{notifications.ChannelMail} }

type user struct {
	ID    int
	Email string
	Slack string
}

func (u user) MailAddress() mail.Address { return mail.Addr(u.Email) }
func (u user) NotificationKey() string   { return notifications.Key("user", u.ID) }
func (u user) NotificationRoute(channel string) any {
	if channel == notifications.ChannelSlack {
		return u.Slack
	}
	return nil
}

var ana = user{ID: 1, Email: "ana@example.com"}

type setup struct {
	env       map[string]string
	configure func(*origo.Config, *notifications.Config)
	routes    func(*core.App)
}

func options(s setup) origo.Options[core.App] {
	return origo.Options[core.App]{
		Env: origo.NewEnv(s.env),
		Configure: func(cfg *origo.Config, _ *origo.Env) {
			origo.Section[mail.Config](cfg).From = mail.Addr("app@example.com")
			if s.configure != nil {
				s.configure(cfg, origo.Section[notifications.Config](cfg))
			}
		},
		Routes: s.routes,
	}
}

// run calls f in a command of an app with o.
func run(t *testing.T, o origo.Options[core.App], f func(context.Context)) {
	t.Helper()
	var cmd *core.Command[core.NoInput, core.NoOutput]
	routes := o.Routes
	o.Routes = func(a *core.App) {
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

// category returns that of the failure a command would declare.
func category(err error) string {
	for name, ok := range map[string]bool{
		"invalid":     errors.Is(err, notifications.InvalidNotification{}),
		"unavailable": errors.Is(err, notifications.DeliveryFailed{}),
	} {
		if ok {
			return name
		}
	}
	if _, ok := errors.AsType[notifications.RateLimited](err); ok {
		return "limited"
	}
	return ""
}

func TestMail(t *testing.T) {
	o, sent := mailtest.Isolate(options(setup{configure: func(cfg *origo.Config, _ *notifications.Config) {
		origo.Section[mail.Config](cfg).Mailers = map[string]mail.MailerConfig{"bulk": {Driver: mail.Log}}
	}}))
	run(t, o, func(ctx context.Context) {
		n := paid{via: []string{"mail", "mail"}, mailer: "bulk"}
		if err := notifications.Send(ctx, ana, n); err != nil {
			t.Error(err)
		}
		if err := notifications.Route("mail", "ops@example.com").Send(ctx, paid{}); err != nil {
			t.Error(err)
		}
		if err := notifications.SendMany(ctx, []user{ana, {ID: 2, Email: "bob@example.com"}}, n); err != nil {
			t.Error(err)
		}
		if err := notifications.SendMany(ctx, []user{}, n); err != nil {
			t.Error(err)
		}
		if err := notifications.Send(ctx, ana, paid{}); err != nil { // opted out
			t.Error(err)
		}
	})
	mailtest.AssertSentCount(t, sent, 4)
	mailtest.AssertSentTo(t, sent, "ops@example.com")
	if m := sent.Messages(); m[0].Mailer != "bulk" || m[1].Mailer != "" || !m[3].Message.HasTo("bob@example.com") || m[0].Message.Subject != "Paid" {
		t.Errorf("messages = %+v", m)
	}
}

// Nothing is sent when one of the messages can't be built.
func TestNothingSentOnInvalid(t *testing.T) {
	errMail := errors.New("no template")
	for name, c := range map[string]struct {
		to   any
		n    notifications.Notification
		want error
		text string
	}{
		"unknown channel":  {ana, paid{via: []string{"mail", "sms"}}, notifications.ErrUnknownChannel, `unknown channel "sms" (available: broadcast, database, log, mail, slack, webhook)`},
		"no slack route":   {ana, paid{via: []string{"mail", "slack"}}, notifications.ErrNoRoute, "user has no route"},
		"no mail address":  {user{ID: 3}, paid{via: []string{"log", "mail"}}, notifications.ErrNoRoute, "(mail)"},
		"no route at all":  {"ana", paid{via: []string{"mail"}}, notifications.ErrNoRoute, "string has no route"},
		"no default":       {notifications.Route("slack", notifications.DefaultRoute), paid{}, notifications.ErrNoRoute, "NOTIFICATIONS_SLACK_URL is not set"},
		"unsupported":      {ana, bare{}, notifications.ErrUnsupported, "has no method ToMail"},
		"ToMail fails":     {ana, paid{via: []string{"log", "mail"}, mail: errMail}, errMail, "no template"},
		"unknown mailer":   {ana, paid{via: []string{"mail"}, mailer: "x"}, mail.ErrUnknownMailer, ""},
		"nil recipient":    {(*user)(nil), paid{via: []string{"mail"}}, notifications.ErrInvalid, "a recipient is nil"},
		"nil notification": {ana, nil, notifications.ErrInvalid, "the notification is nil"},
		"bad mail route":   {notifications.Route("mail", 1), paid{}, notifications.ErrInvalid, "not int"},
		"bad key":          {notifications.Route("broadcast", "42"), paid{}, notifications.ErrInvalid, `such as "user:42"`},
		"no database":      {ana, paid{via: []string{"mail", "database"}}, db.ErrNotConfigured, "(database)"},
		"http":             {notifications.Route("webhook", "http://example.com/secret"), paid{}, notifications.ErrInvalid, "must use https"},
		"credentials":      {notifications.Route("webhook", "https://u:secret@example.com"), paid{}, notifications.ErrInvalid, "must not contain credentials"},
		"other scheme":     {notifications.Route("webhook", "file:///secret"), paid{}, notifications.ErrInvalid, "it must be a URL"},
		"bad header":       {notifications.Route("webhook", "https://example.com"), paid{hook: &notifications.WebhookMessage{Headers: map[string]string{"X": "secret\r\nY: 1"}}}, notifications.ErrInvalid, "invalid header"},
		"bad payload":      {notifications.Route("webhook", "https://example.com"), paid{hook: &notifications.WebhookMessage{Payload: make(chan int)}}, notifications.ErrInvalid, "encode"},
		"empty slack":      {notifications.Route("slack", "https://example.com"), paid{slack: &notifications.SlackMessage{}}, notifications.ErrInvalid, "needs a Text"},
	} {
		t.Run(name, func(t *testing.T) {
			var log bytes.Buffer
			o, sent := mailtest.Isolate(options(setup{configure: func(_ *origo.Config, c *notifications.Config) {
				c.Logger = slog.New(slog.NewTextHandler(&log, nil))
			}}))
			run(t, o, func(ctx context.Context) {
				err := notifications.To(notifications.Route("mail", "first@example.com")).To(c.to).Send(ctx, c.n)
				_, queued := notifications.To(c.to).Queued(ctx, c.n)
				for _, err := range []error{err, queued} {
					if !errors.Is(err, c.want) || !strings.Contains(err.Error(), c.text) || strings.Contains(err.Error(), "secret") {
						t.Errorf("error = %v", err)
					}
					e, ok := errors.AsType[*notifications.SendError](err)
					if !ok || len(e.Sent) != 0 || len(e.Failed) == 0 {
						t.Errorf("error = %#v", err)
					}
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
	var got []string
	o, sent := mailtest.Isolate(options(setup{routes: func(a *core.App) {
		a.On(notifications.Sent).Command(func(_ context.Context, d notifications.Delivery) (core.NoOutput, core.NoErrors) {
			got = append(got, "sent "+d.Type+" "+d.Channel+" "+d.Recipient)
			return core.NoOutput{}, errors.New("a listener's error is only logged")
		})
		a.On(notifications.Failed).Command(func(_ context.Context, f notifications.Failure) (core.NoOutput, core.NoErrors) {
			got = append(got, "failed "+f.Channel+" "+f.Error)
			return core.NoOutput{}, nil
		})
	}}))
	errDown := errors.New("smtp is down")
	sent.FailNext(errDown)
	run(t, o, func(ctx context.Context) {
		err := notifications.Send(ctx, ana, paid{via: []string{"mail", "log"}})
		e, ok := errors.AsType[*notifications.SendError](err)
		if !ok || len(e.Sent) != 1 || e.Sent[0].Channel != "log" || len(e.Failed) != 1 || e.Failed[0].Channel != "mail" || e.Failed[0].Recipient != "user:1" {
			t.Errorf("error = %#v", err)
		}
		if !errors.Is(err, errDown) || !errors.Is(err, notifications.ErrDelivery) || category(err) != "unavailable" {
			t.Errorf("error = %v (%s)", err, category(err))
		}
	})
	want := []string{`failed mail notifications (mail) "invoice.paid" to "user:1": smtp is down`, "sent invoice.paid log user:1"}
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

var insecure = map[string]string{"NOTIFICATIONS_ALLOW_INSECURE_URLS": "true", "NOTIFICATIONS_TIMEOUT": "1s"}

func TestWebhookAndSlack(t *testing.T) {
	url, hits := receiver(t, 200, nil, "ok")
	env := map[string]string{"NOTIFICATIONS_SLACK_URL": url, "NOTIFICATIONS_ALLOW_INSECURE_URLS": "true"}
	run(t, options(setup{env: env}), func(ctx context.Context) {
		msg := notifications.SlackMessage{Text: "Paid"}.Header("Paid").Section(notifications.EscapeSlack("<!channel> & co")).Divider().Context("today").Button("Open", "https://example.com")
		to := notifications.Route("webhook", url).Route("slack", notifications.DefaultRoute)
		if err := to.Send(ctx, paid{Amount: 7, slack: &msg}); err != nil {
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

func TestSlackMessageIsImmutable(t *testing.T) {
	base := notifications.SlackMessage{Text: "x"}.Divider().Divider().Divider()
	a, b := base.Header("a"), base.Header("b")
	if len(base.Blocks) != 3 || a.Blocks[3]["text"].(map[string]any)["text"] != "a" || b.Blocks[3]["text"].(map[string]any)["text"] != "b" {
		t.Errorf("a = %v, b = %v", a, b)
	}
}

func TestHTTPFailures(t *testing.T) {
	for _, c := range []struct {
		status   int
		header   map[string]string
		is       error
		category string
		after    time.Duration
	}{
		{500, nil, notifications.ErrDelivery, "unavailable", 0},
		{408, nil, notifications.ErrDelivery, "unavailable", 0},
		{409, nil, notifications.ErrDelivery, "unavailable", 0},
		{404, nil, notifications.ErrRejected, "invalid", 0},
		{302, map[string]string{"Location": "/other"}, notifications.ErrRejected, "invalid", 0},
		{429, map[string]string{"Retry-After": "30"}, notifications.ErrRateLimited, "limited", 30 * time.Second},
		{429, map[string]string{"Retry-After": "999999999"}, notifications.ErrRateLimited, "limited", 24 * time.Hour},
		{429, map[string]string{"Retry-After": "-5"}, notifications.ErrRateLimited, "unavailable", 0},
		{429, nil, notifications.ErrRateLimited, "unavailable", 0},
	} {
		url, hits := receiver(t, c.status, c.header, "no_service\n")
		run(t, options(setup{env: insecure}), func(ctx context.Context) {
			err := notifications.Route("slack", url).Send(ctx, paid{})
			if !errors.Is(err, c.is) || !errors.Is(err, notifications.ErrDelivery) || category(err) != c.category {
				t.Errorf("%d: %v (%s)", c.status, err, category(err))
				return
			}
			e, _ := errors.AsType[*notifications.Error](err)
			if e.RetryAfter != c.after || !strings.Contains(e.Error(), `"no_service\n"`) || errors.Is(err, notifications.ErrRejected) != (c.is == notifications.ErrRejected) {
				t.Errorf("%d: %v after %v", c.status, e, e.RetryAfter)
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
	env := map[string]string{"NOTIFICATIONS_ALLOW_INSECURE_URLS": "true", "NOTIFICATIONS_TIMEOUT": "50ms"}
	run(t, options(setup{env: env}), func(ctx context.Context) {
		err := notifications.Route("webhook", slow.URL+"/secret").Send(ctx, paid{})
		if !errors.Is(err, context.DeadlineExceeded) || category(err) != "unavailable" || strings.Contains(err.Error(), "secret") {
			t.Errorf("error = %v", err)
		}
	})
}

func TestPrivateAddressesAreRefused(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("reached") }))
	defer srv.Close()
	run(t, options(setup{}), func(ctx context.Context) {
		for _, url := range []string{srv.URL, strings.Replace(srv.URL, "127.0.0.1", "localhost", 1), "https://169.254.169.254/", "https://[::ffff:10.0.0.1]/", "https://0.0.0.0/", "https://100.64.0.1", "https://[64:ff9b::a00:1]"} {
			err := notifications.Route("webhook", url).Send(ctx, paid{})
			if !errors.Is(err, notifications.ErrInvalid) || !strings.Contains(err.Error(), "not on a public address") {
				t.Errorf("%s: %v", url, err)
			}
		}
	})
}

// roundTrip encodes and decodes a job, as a queue does.
func roundTrip(t *testing.T, jobs []notifications.Queued) (out []notifications.Queued) {
	t.Helper()
	data, err := json.Marshal(jobs)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestQueued(t *testing.T) {
	url, hits := receiver(t, 200, nil, "ok")
	var log bytes.Buffer
	var broadcast notifications.BroadcastMessage
	o, sent := mailtest.Isolate(options(setup{
		env: map[string]string{"NOTIFICATIONS_SLACK_URL": url, "NOTIFICATIONS_ALLOW_INSECURE_URLS": "true"},
		configure: func(_ *origo.Config, c *notifications.Config) {
			c.Logger = slog.New(slog.NewTextHandler(&log, nil))
		},
		routes: func(a *core.App) {
			a.On(notifications.Broadcast).Command(func(_ context.Context, m notifications.BroadcastMessage) (core.NoOutput, core.NoErrors) {
				broadcast = m
				return core.NoOutput{}, nil
			})
		},
	}))
	run(t, o, func(ctx context.Context) {
		to := notifications.Route("mail", "ana@example.com").Route("webhook", url).
			Route("slack", notifications.DefaultRoute).Route("broadcast", "user:1").Route("log", nil)
		jobs, err := notifications.To(to, ana).Via("mail").Queued(ctx, paid{Amount: 7})
		if err != nil || len(jobs) != 2 || jobs[0].ID == jobs[1].ID || jobs[1].Recipient != "user:1" {
			t.Errorf("Queued = %+v, %v", jobs, err)
		}
		jobs, err = to.Queued(ctx, paid{Amount: 7})
		if err != nil || len(jobs) != 5 {
			t.Errorf("Queued = %+v, %v", jobs, err)
		}
		mailtest.AssertNothingSent(t, sent)
		for _, job := range roundTrip(t, jobs) {
			if job.Channel == "slack" && strings.Contains(string(job.Message), url) {
				t.Errorf("the job stores the configured URL: %s", job.Message)
			}
			if job.ID != jobs[0].ID {
				t.Errorf("channels have different IDs")
			}
			if _, err := notifications.Deliver(ctx, job); err != nil {
				t.Errorf("Deliver(%s) = %v", job.Channel, err)
			}
		}
	})
	mailtest.AssertSentTo(t, sent, "ana@example.com")
	if len(hits()) != 2 || string(broadcast.Data) != `{"amount":7}` || broadcast.Type != "invoice.paid" || broadcast.CreatedAt.IsZero() {
		t.Errorf("hits = %v, broadcast = %+v", hits(), broadcast)
	}
	if s := log.String(); !strings.Contains(s, "type=invoice.paid") || !strings.Contains(s, "data=map[amount:7]") {
		t.Errorf("log = %s", s)
	}
}

func TestDeliverErrors(t *testing.T) {
	limited, _ := receiver(t, 429, map[string]string{"Retry-After": "7"}, "")
	var failures int
	run(t, options(setup{env: insecure, routes: func(a *core.App) {
		a.On(notifications.Failed).Command(func(context.Context, notifications.Failure) (core.NoOutput, core.NoErrors) {
			failures++
			return core.NoOutput{}, nil
		})
	}}), func(ctx context.Context) {
		job := func(channel, message string) error {
			_, err := notifications.Deliver(ctx, notifications.Queued{ID: "1", Type: "x", Channel: channel, Message: jsontext.Value(message)})
			return err
		}
		for channel, message := range map[string]string{"sms": `{}`, "mail": `[]`, "webhook": `{"url":"ftp://x","body":null}`, "slack": `{"body":"e30="}`} {
			if err := job(channel, message); category(err) != "invalid" {
				t.Errorf("%s: %v (%s)", channel, err, category(err))
			}
		}
		err := job("webhook", `{"url":"`+limited+`","body":"e30="}`)
		if e, ok := errors.AsType[notifications.RateLimited](err); !ok || e.RetryAfter != 7 {
			t.Errorf("limited = %v", err)
		}
	})
	if failures != 5 {
		t.Errorf("%d Failed events", failures)
	}
}

// Deliver is a command of the app, and its declared failures reach the client.
func TestDeliverOverHTTP(t *testing.T) {
	limited, _ := receiver(t, 429, map[string]string{"Retry-After": "7"}, "")
	o := options(setup{env: insecure, routes: func(a *core.App) {
		a.HTTP("POST /deliver").Command(notifications.Deliver)
	}})
	o.Config.HTTP = &web.Config{}
	c := origotest.New(t, o)
	c.HTTP("POST /deliver", origotest.JSON(notifications.Queued{ID: "1", Type: "x", Channel: "sms", Message: jsontext.Value("{}")})).Category(core.CategoryInvalid)
	c.HTTP("POST /deliver", origotest.JSON(notifications.Queued{ID: "1", Type: "x", Channel: "webhook", Message: jsontext.Value(`{"url":"` + limited + `","body":"e30="}`)})).
		Category(core.CategoryLimited).Header("Retry-After", "7")
}

// sms is a custom channel, and queue makes it queueable.
type sms struct{ out *[]string }

type texter interface{ ToSMS() string }

type code struct{ Code string }

func (code) Type() string                      { return "login.code" }
func (code) Via(context.Context, any) []string { return []string{"sms"} }
func (c code) ToSMS() string                   { return "code " + c.Code }

func (s sms) Send(ctx context.Context, to any, n notifications.Notification) error {
	m, err := smsQueue{s}.Prepare(ctx, to, n)
	if err != nil {
		return err
	}
	return smsQueue{s}.send(ctx, m.(smsMessage))
}

type smsMessage struct{ To, Text string }

type smsQueue struct{ sms }

func (smsQueue) Prepare(_ context.Context, to any, n notifications.Notification) (any, error) {
	t, ok := n.(texter)
	if !ok {
		return nil, notifications.ErrUnsupported
	}
	r, err := notifications.RouteFor("sms", to)
	if err != nil {
		return nil, err
	}
	return smsMessage{r.(string), t.ToSMS()}, nil
}

func (s smsQueue) Deliver(ctx context.Context, data jsontext.Value) error {
	var m smsMessage
	if err := json.Unmarshal(data, &m); err != nil {
		return err
	}
	return s.send(ctx, m)
}

func (s sms) send(ctx context.Context, m smsMessage) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	*s.out = append(*s.out, m.To+": "+m.Text)
	return nil
}

func TestCustomChannel(t *testing.T) {
	var out []string
	to := notifications.Route("sms", "+39 1")
	for name, c := range map[string]notifications.Channel{"plain": sms{&out}, "queueable": smsQueue{sms{&out}}} {
		out = nil
		run(t, options(setup{configure: func(_ *origo.Config, cfg *notifications.Config) {
			cfg.Channels = map[string]notifications.Channel{"sms": c}
		}}), func(ctx context.Context) {
			if err := to.Send(ctx, code{"1"}); err != nil {
				t.Error(err)
			}
			if err := notifications.Send(ctx, ana, code{"1"}); !errors.Is(err, notifications.ErrNoRoute) || category(err) != "invalid" {
				t.Errorf("no route = %v", err)
			}
			if err := to.Send(ctx, bare{}); !errors.Is(err, notifications.ErrUnsupported) {
				t.Errorf("unsupported = %v", err)
			}
			jobs, err := to.Queued(ctx, code{"2"})
			if name == "plain" {
				if !errors.Is(err, notifications.ErrNotQueueable) || jobs != nil {
					t.Errorf("Queued = %v, %v", jobs, err)
				}
				return
			}
			if err != nil {
				t.Error(err)
			}
			for _, j := range roundTrip(t, jobs) {
				if _, err := notifications.Deliver(ctx, j); err != nil {
					t.Error(err)
				}
			}
		})
		want := []string{"+39 1: code 1"}
		if name == "queueable" {
			want = append(want, "+39 1: code 2")
		}
		if !slices.Equal(out, want) {
			t.Errorf("%s: %q", name, out)
		}
	}
	notificationtest.Run(t, smsQueue{sms{&out}}, to, code{"3"})
	notificationtest.Run(t, sms{&out}, to, code{"3"})
}

func TestConfigErrors(t *testing.T) {
	for want, s := range map[string]setup{
		"NOTIFICATIONS_SLACK_URL: the URL must use https":     {env: map[string]string{"NOTIFICATIONS_SLACK_URL": "http://secret"}},
		"NOTIFICATIONS_WEBHOOK_URL: the URL must not contain": {env: map[string]string{"NOTIFICATIONS_WEBHOOK_URL": "https://a:secret@b"}},
		"NOTIFICATIONS_SLACK_URL: it must be a URL":           {env: map[string]string{"NOTIFICATIONS_SLACK_URL": "https://secret host"}},
		"NOTIFICATIONS_TIMEOUT must not be negative":          {env: map[string]string{"NOTIFICATIONS_TIMEOUT": "-1s"}},
		"a name in Channels must be":                          {configure: channels("SMS secret", sms{})},
		`channel "sms" is nil`:                                {configure: channels("sms", nil)},
	} {
		_, err := origo.New(options(s))
		if err == nil || !strings.Contains(err.Error(), want) || strings.Contains(err.Error(), "secret") {
			t.Errorf("New = %v, want %q", err, want)
		}
	}
}

func channels(name string, c notifications.Channel) func(*origo.Config, *notifications.Config) {
	return func(_ *origo.Config, cfg *notifications.Config) {
		cfg.Channels = map[string]notifications.Channel{name: c}
	}
}

func TestDeployAndAbout(t *testing.T) {
	builtin := func(env map[string]string, args ...string) string {
		t.Helper()
		var out bytes.Buffer
		o := options(setup{env: env, configure: channels("sms", sms{})})
		origo.Builtin(o, args, &out, &out)
		return out.String()
	}
	out := builtin(map[string]string{"NOTIFICATIONS_SLACK_URL": "http://hooks.example.com/secret", "NOTIFICATIONS_ALLOW_INSECURE_URLS": "true"}, "deploy:check")
	for _, want := range []string{"NOTIFICATIONS_ALLOW_INSECURE_URLS is set", "NOTIFICATIONS_SLACK_URL is not an https URL"} {
		if !strings.Contains(out, want) {
			t.Errorf("deploy:check lacks %q: %s", want, out)
		}
	}
	if strings.Contains(out, "secret") || strings.Contains(builtin(nil, "deploy:check"), "NOTIFICATIONS_") {
		t.Errorf("deploy:check = %s", out)
	}
	if out := builtin(nil, "about"); !strings.Contains(out, "channels broadcast, database, log, mail, slack, sms, webhook") {
		t.Errorf("about = %s", out)
	}
}

func TestConcurrentSends(t *testing.T) {
	url, hits := receiver(t, 200, nil, "")
	o, sent := mailtest.Isolate(options(setup{env: insecure}))
	run(t, o, func(ctx context.Context) {
		p := notifications.To(ana)
		var wg sync.WaitGroup
		for range 50 {
			wg.Go(func() {
				if err := p.To(notifications.Route("webhook", url)).Send(ctx, paid{via: []string{"mail"}}); err != nil {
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
	if err := notifications.Send(t.Context(), ana, paid{}); err == nil {
		t.Error("Send worked without an app")
	}
}

func TestTableSQL(t *testing.T) {
	for _, d := range []db.Dialect{db.Postgres, db.SQLite} {
		sql, err := schema.SQLFor(d, "notifications", notifications.NotificationsTable)
		if err != nil || len(sql) != 3 {
			t.Errorf("SQL = %q, %v", sql, err)
		}
	}
}

func TestErrorIdentity(t *testing.T) {
	run(t, options(setup{}), func(ctx context.Context) {
		_, err := notifications.Deliver(ctx, notifications.Queued{ID: "1", Type: "x", Channel: "sms"})
		if _, ok := errors.AsType[*notifications.Error](error(err)); !ok || !errors.Is(err, notifications.ErrUnknownChannel) {
			t.Errorf("Deliver = %#v", err)
		}
	})
}

// Clients follow their own notifications with a subscription of the app.
func TestBroadcastReachesTheBroker(t *testing.T) {
	broker := core.NewMemoryBroker()
	var got []string
	stop, err := broker.Subscribe(t.Context(), "notifications.broadcast/user:1", func(data []byte) { got = append(got, string(data)) })
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	o := options(setup{routes: func(a *core.App) {
		a.WS("notifications").Subscribe(notifications.Broadcast, func(context.Context, core.NoInput) (string, core.NoErrors) { return "user:1", nil })
	}})
	o.Config = origo.Config{Broker: broker, HTTP: &web.Config{}, WS: &ws.Config{}, Clock: func() time.Time { return time.Unix(0, 0).UTC() }}
	run(t, o, func(ctx context.Context) {
		if err := notifications.SendMany(ctx, []user{ana, {ID: 2}}, paid{via: []string{"broadcast"}, Amount: 3}); err != nil {
			t.Error(err)
		}
	})
	if len(got) != 1 || !strings.Contains(got[0], `"type":"invoice.paid","data":{"amount":3},"created_at":"1970-01-01T00:00:00Z"`) {
		t.Errorf("published %q", got)
	}
}

type failingMailTransport struct{ err error }

func (f failingMailTransport) Send(context.Context, mail.Message) error { return f.err }

func TestMailProviderErrorsMapToNotificationsSentinels(t *testing.T) {
	for _, tc := range []struct {
		name      string
		transport error
		wantErr   error
		wantFail  error
	}{
		{"rejected", mail.ErrRejected, notifications.ErrRejected, notifications.InvalidNotification{}},
		{"rate limited", mail.ErrRateLimited, notifications.ErrRateLimited, notifications.DeliveryFailed{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := options(setup{})
			configure := o.Configure
			o.Configure = func(cfg *origo.Config, env *origo.Env) {
				configure(cfg, env)
				origo.Section[mail.Config](cfg).Transport = failingMailTransport{tc.transport}
			}
			run(t, o, func(ctx context.Context) {
				err := notifications.Send(ctx, ana, paid{via: []string{"mail"}, Amount: 1})
				if !errors.Is(err, notifications.ErrDelivery) || !errors.Is(err, tc.wantErr) || !errors.Is(err, tc.transport) {
					t.Fatalf("Send = %v, want ErrDelivery + %v + %v", err, tc.wantErr, tc.transport)
				}
				if !errors.Is(err, tc.wantFail) {
					t.Errorf("Send = %v, want failure %T", err, tc.wantFail)
				}
			})
		})
	}
}

func TestRetryAfterUsesAppClockAndTrimsSpace(t *testing.T) {
	frozen := time.Date(2030, 6, 15, 12, 0, 0, 0, time.UTC)
	dateHeader := frozen.Add(45 * time.Second).Format(http.TimeFormat)
	for _, tc := range []struct {
		name   string
		header string
		want   time.Duration
	}{
		{"date relative to app clock", dateHeader, 45 * time.Second},
		{"seconds with whitespace", " 12 ", 12 * time.Second},
		{"overflowing seconds capped", "99999999999999999999999999", 24 * time.Hour},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Retry-After", tc.header)
				w.WriteHeader(http.StatusTooManyRequests)
			}))
			t.Cleanup(srv.Close)
			o := options(setup{env: map[string]string{"NOTIFICATIONS_ALLOW_INSECURE_URLS": "true"}})
			o.Config.Clock = func() time.Time { return frozen }
			run(t, o, func(ctx context.Context) {
				err := notifications.Route("webhook", srv.URL).Send(ctx, paid{})
				e, ok := errors.AsType[*notifications.Error](err)
				if !ok || !errors.Is(err, notifications.ErrRateLimited) || e.RetryAfter != tc.want {
					t.Fatalf("Send = %v (RetryAfter=%v), want %v", err, e.RetryAfter, tc.want)
				}
			})
		})
	}
}

func TestViaEmptySuppressesDelivery(t *testing.T) {
	o, sent := mailtest.Isolate(options(setup{}))
	run(t, o, func(ctx context.Context) {
		if err := notifications.To(ana).Via().Send(ctx, paid{via: []string{"mail"}, Amount: 1}); err != nil {
			t.Fatalf("Via() on Notifiable = %v", err)
		}
		if err := notifications.To(notifications.Route("mail", "ops@example.com")).Via().Send(ctx, paid{Amount: 1}); err != nil {
			t.Fatalf("Via() on Route = %v", err)
		}
	})
	mailtest.AssertSentCount(t, sent, 0)
}

func TestLiteralPrivateIPRejectedAtPrepareAndValidate(t *testing.T) {
	// Config validation rejects literal private IP when AllowInsecureURLs is false.
	if _, err := origo.New(options(setup{env: map[string]string{"NOTIFICATIONS_WEBHOOK_URL": "https://127.0.0.1/hook"}})); err == nil {
		t.Error("New accepted literal loopback webhook URL")
	}
	// Multi-recipient Send rejects literal private IP during prepare so earlier channels send nothing.
	o, sent := mailtest.Isolate(options(setup{}))
	run(t, o, func(ctx context.Context) {
		err := notifications.To(ana, notifications.Route("webhook", "https://169.254.169.254/latest")).
			Send(ctx, paid{via: []string{"mail"}, Amount: 1})
		if !errors.Is(err, notifications.ErrInvalid) {
			t.Fatalf("Send = %v, want ErrInvalid", err)
		}
		if _, err := notifications.Route("webhook", "https://127.0.0.1/hook").Queued(ctx, paid{}); !errors.Is(err, notifications.ErrInvalid) {
			t.Fatalf("Queued = %v, want ErrInvalid", err)
		}
	})
	mailtest.AssertSentCount(t, sent, 0)
}

func TestDeliverRejectsMalformedQueuedHeadersAndBroadcastKey(t *testing.T) {
	run(t, options(setup{env: map[string]string{"NOTIFICATIONS_ALLOW_INSECURE_URLS": "true"}}), func(ctx context.Context) {
		_, err := notifications.Deliver(ctx, notifications.Queued{
			ID:      "1",
			Type:    "x",
			Channel: notifications.ChannelWebhook,
			Message: []byte(`{"url":"http://127.0.0.1/hook","headers":{"Bad\r\nHeader":"v"},"body":{}}`),
		})
		if !errors.Is(err, notifications.ErrInvalid) || !errors.Is(err, notifications.InvalidNotification{}) {
			t.Errorf("Deliver bad header = %v, want ErrInvalid + InvalidNotification", err)
		}
		_, err = notifications.Deliver(ctx, notifications.Queued{
			ID:      "2",
			Type:    "x",
			Channel: notifications.ChannelBroadcast,
			Message: []byte(`{"key":"no-colon","message":{"id":"2","type":"x","data":{}}}`),
		})
		if !errors.Is(err, notifications.ErrInvalid) || !errors.Is(err, notifications.InvalidNotification{}) {
			t.Errorf("Deliver bad broadcast key = %v, want ErrInvalid + InvalidNotification", err)
		}
	})
}

type wrappedRetryChannel struct{}

func (wrappedRetryChannel) Send(context.Context, any, notifications.Notification) error {
	return fmt.Errorf("sms provider: %w", &notifications.Error{Kind: notifications.ErrDelivery, RetryAfter: 15 * time.Second})
}

func TestWrappedRetryAfterPreserved(t *testing.T) {
	o := options(setup{configure: func(_ *origo.Config, c *notifications.Config) {
		c.Channels = map[string]notifications.Channel{"sms": wrappedRetryChannel{}}
	}})
	run(t, o, func(ctx context.Context) {
		err := notifications.To(ana).Via("sms").Send(ctx, paid{})
		e, ok := errors.AsType[*notifications.Error](err)
		if !ok || e.RetryAfter != 15*time.Second || !errors.Is(err, notifications.RateLimited{RetryAfter: 15}) {
			t.Fatalf("Send = %v (RetryAfter=%v), want RateLimited{15}", err, e.RetryAfter)
		}
	})
}

func TestFailoverMixedMailErrorsStayRetryable(t *testing.T) {
	o := options(setup{})
	configure := o.Configure
	o.Configure = func(cfg *origo.Config, env *origo.Env) {
		configure(cfg, env)
		origo.Section[mail.Config](cfg).Transport = failingMailTransport{
			&mail.Error{
				Kind:   mail.ErrDelivery,
				Mailer: mail.Failover,
				Op:     "send",
				Err:    errors.Join(mail.ErrRejected, errors.New("backup smtp timeout")),
			},
		}
	}
	run(t, o, func(ctx context.Context) {
		err := notifications.Send(ctx, ana, paid{via: []string{"mail"}, Amount: 1})
		if errors.Is(err, notifications.ErrRejected) || errors.Is(err, notifications.InvalidNotification{}) {
			t.Fatalf("mixed failover error was marked permanently rejected: %v", err)
		}
		if !errors.Is(err, notifications.DeliveryFailed{}) {
			t.Errorf("mixed failover error = %v, want DeliveryFailed", err)
		}
	})
}
