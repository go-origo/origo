package sms_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/channel"
	"github.com/go-origo/origo/internal/commit"
	"github.com/go-origo/origo/internal/job"
	"github.com/go-origo/origo/sms"
	"github.com/go-origo/origo/sms/smstest"
	"github.com/go-origo/origo/sms/telnyx"
	"github.com/go-origo/origo/sms/twilio"
	origotest "github.com/go-origo/origo/testing"
	"github.com/go-origo/origo/web"
)

const phone = "+15555550123"

type transportFunc func(context.Context, sms.Message) error

func (f transportFunc) Send(ctx context.Context, m sms.Message) error { return f(ctx, m) }

// app returns a function that runs f inside a command of an app.
func app(t *testing.T, env map[string]string, configure func(*sms.Config)) func(f func(context.Context)) {
	t.Helper()
	var run *core.Command[core.NoInput, core.NoOutput]
	var f func(context.Context)
	a, err := origo.New(origo.Options[core.App]{
		Env: origo.NewEnv(env),
		Configure: func(cfg *origo.Config, _ *origo.Env) {
			c := origo.Section[sms.Config](cfg)
			c.Logger = slog.New(slog.DiscardHandler)
			c.Drivers = []sms.Driver{telnyx.Driver, twilio.Driver}
			if configure != nil {
				configure(c)
			}
		},
		Register: func(a *core.App) {
			run = a.Command(func(ctx context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
				f(ctx)
				return core.NoOutput{}, nil
			})
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.Close(context.Background()) })
	return func(do func(context.Context)) {
		t.Helper()
		f = do
		if _, err := run.Call(t.Context(), core.NoInput{}); err != nil {
			t.Fatal(err)
		}
	}
}

func TestSend(t *testing.T) {
	var got []sms.Message
	record := func(name string) sms.Transport {
		return transportFunc(func(ctx context.Context, m sms.Message) error {
			if at, ok := ctx.Deadline(); !ok || time.Until(at) > 3*time.Second {
				t.Errorf("%s: deadline %v, want SMS_TIMEOUT", name, at)
			}
			if id, err := uuid.Parse(m.ID); err != nil || id[6]>>4 != 7 {
				t.Errorf("ID = %q, want a UUIDv7", m.ID)
			}
			m.ID = name
			got = append(got, m)
			return nil
		})
	}
	run := app(t, map[string]string{
		"SMS_FROM": "+1 555 555 0100", "SMS_TIMEOUT": "3s",
		"SMS_SENDERS": "alerts,plain", "SMS_ALERTS_FROM": "Acme",
	}, func(c *sms.Config) {
		c.Transport = record("default")
		for name, sc := range c.Senders {
			sc.Transport = record(name)
			c.Senders[name] = sc
		}
	})
	run(func(ctx context.Context) {
		for _, err := range []error{
			sms.To("+1 (555) 555-0123").Send(ctx, sms.Text("Hi")),
			sms.Use("alerts").To("00390255500100").Send(ctx, sms.Text("Hi")),
			sms.To(phone).Use("plain").Send(ctx, sms.Text("Hi")),
			sms.To(phone).Use("alerts").From("12345").Send(ctx, sms.Text("Hi")),
		} {
			if err != nil {
				t.Error(err)
			}
		}
	})
	want := []sms.Message{
		{ID: "default", From: "+15555550100", To: phone, Text: "Hi"},
		{ID: "alerts", From: "Acme", To: "+390255500100", Text: "Hi"},
		{ID: "plain", From: "+15555550100", To: phone, Text: "Hi"},
		{ID: "alerts", From: "12345", To: phone, Text: "Hi"},
	}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("sent %v\nwant %v", got, want)
	}
}

func TestInvalidMessages(t *testing.T) {
	texts := &smstest.Fake{}
	run := app(t, nil, func(c *sms.Config) { c.Transport = texts })
	run(func(ctx context.Context) {
		for name, tt := range map[string]struct {
			p    sms.Pending
			text string
			want error
		}{
			"national number": {sms.To("555-0123"), "Hi", sms.ErrInvalidNumber},
			"no number":       {sms.Pending{}, "Hi", sms.ErrInvalidNumber},
			"no text":         {sms.To(phone), " \n", sms.ErrInvalidMessage},
			"not UTF-8":       {sms.To(phone), "\xff", sms.ErrInvalidMessage},
			"bad from number": {sms.To(phone).From("+555"), "Hi", sms.ErrInvalidMessage},
			"from without +":  {sms.To(phone).From("1 (555) 555-0100"), "Hi", sms.ErrInvalidMessage},
			"control in from": {sms.To(phone).From("Ac\x00me"), "Hi", sms.ErrInvalidMessage},
			"unknown sender":  {sms.To(phone).Use("nobody"), "Hi", sms.ErrUnknownSender},
		} {
			for method, err := range map[string]error{"Send": tt.p.Send(ctx, sms.Text(tt.text)), "queued": tt.p.Send(ctx, queued(tt.text))} {
				e, ok := errors.AsType[*sms.Error](err)
				if !ok || !errors.Is(err, tt.want) || !e.Permanent() || strings.Contains(err.Error(), "555") {
					t.Errorf("%s: %s = %v, want a permanent %v without the number", name, method, err, tt.want)
				}
			}
		}
	})
	smstest.AssertNothingSent(t, texts)
	if err := sms.To(phone).Send(t.Context(), sms.Text("Hi")); err == nil {
		t.Error("Send outside a command succeeded")
	}
}

func TestError(t *testing.T) {
	provider := func(err error) *sms.Error { return &sms.Error{Kind: sms.ErrDelivery, Err: err} }
	for name, tt := range map[string]struct {
		err       *sms.Error
		permanent bool
		category  core.Category
		text      string
	}{
		"number":       {&sms.Error{Kind: sms.ErrInvalidNumber}, true, core.CategoryInvalid, "sms: invalid phone number"},
		"from":         {&sms.Error{Kind: sms.ErrMissingFrom, Detail: "set SMS_FROM"}, true, "", "sms: set SMS_FROM"},
		"credentials":  {provider(sms.ErrUnauthorized), true, "", "sms: delivery failed: sms: provider rejected the credentials"},
		"rejected":     {provider(sms.ErrRejected), true, "", "sms: delivery failed: sms: provider rejected the message"},
		"recipient":    {provider(errors.Join(sms.ErrRejected, sms.ErrInvalidNumber)), true, core.CategoryInvalid, "sms: delivery failed: sms: provider rejected the message\nsms: invalid phone number"},
		"rate limit":   {provider(sms.ErrRateLimited), false, core.CategoryUnavailable, "sms: delivery failed: sms: provider rate limit exceeded"},
		"unconfirmed":  {provider(errors.Join(sms.ErrUnconfirmed, context.DeadlineExceeded)), true, core.CategoryUnavailable, "sms: delivery failed: sms: the message may have been sent\ncontext deadline exceeded"},
		"down":         {provider(errors.New("no route to host 192.168.100.200:443")), false, core.CategoryUnavailable, "sms: delivery failed: no route to host 192.168.100.200:443"},
		"quoted phone": {provider(errors.New("bad number +1 (555) 555-0123 given")), false, core.CategoryUnavailable, "sms: delivery failed: bad number [number] given"},
	} {
		t.Run(name, func(t *testing.T) {
			if got := tt.err.Permanent(); got != tt.permanent {
				t.Errorf("Permanent = %v", got)
			}
			var category core.Category
			if public, ok := errors.AsType[*core.Error](tt.err); ok {
				category = public.Category
			}
			if category != tt.category {
				t.Errorf("category = %q, want %q", category, tt.category)
			}
			if tt.err.Error() != tt.text {
				t.Errorf("text = %q, want %q", tt.err, tt.text)
			}
		})
	}
}

// slowDown is the error of a transport of the app that says how long to wait.
type slowDown time.Duration

func (slowDown) Error() string               { return "slow down" }
func (s slowDown) RetryAfter() time.Duration { return time.Duration(s) }

func TestRetryAfter(t *testing.T) {
	for name, tt := range map[string]struct {
		err  sms.Error
		want time.Duration
	}{
		"wait":              {sms.Error{Err: sms.ErrRateLimited, Wait: time.Hour}, time.Hour},
		"no wait":           {sms.Error{Err: sms.ErrRateLimited}, time.Minute},
		"no rate limit":     {sms.Error{Err: errors.New("down"), Wait: time.Hour}, 0},
		"nothing":           {sms.Error{}, 0},
		"cause":             {sms.Error{Err: slowDown(time.Hour)}, time.Hour},
		"cause and wait":    {sms.Error{Err: errors.Join(sms.ErrRateLimited, slowDown(time.Hour)), Wait: time.Second}, time.Second},
		"cause and no wait": {sms.Error{Err: errors.Join(sms.ErrRateLimited, slowDown(time.Hour))}, time.Hour},
		"negative cause":    {sms.Error{Err: slowDown(-time.Hour)}, 0},
	} {
		tt.err.Kind = sms.ErrDelivery
		if got := tt.err.RetryAfter(); got != tt.want {
			t.Errorf("%s: RetryAfter = %s, want %s", name, got, tt.want)
		}
	}
}

func TestProviderFailureIsLogged(t *testing.T) {
	var log bytes.Buffer
	down := errors.New("connection refused")
	run := app(t, nil, func(c *sms.Config) {
		c.Logger = slog.New(slog.NewTextHandler(&log, nil))
		c.Transport = transportFunc(func(context.Context, sms.Message) error { return down })
	})
	run(func(ctx context.Context) {
		if err := sms.To(phone).Send(ctx, sms.Text("Your code is 913642")); !errors.Is(err, sms.ErrDelivery) || !errors.Is(err, down) {
			t.Errorf("Send = %v", err)
		}
	})
	if got := log.String(); !strings.Contains(got, "connection refused") || strings.Contains(got, strings.TrimPrefix(phone, "+")) || strings.Contains(got, "913642") {
		t.Errorf("logged %q, want the cause without the number and the text", got)
	}
}

func TestLogDriver(t *testing.T) {
	for _, level := range []slog.Level{slog.LevelInfo, slog.LevelDebug} {
		var log bytes.Buffer
		run := app(t, map[string]string{"SMS_FROM": "+15555550100"}, func(c *sms.Config) {
			c.Logger = slog.New(slog.NewTextHandler(&log, &slog.HandlerOptions{Level: level}))
		})
		run(func(ctx context.Context) {
			if err := sms.To(phone).Send(ctx, sms.Text("Your code is 913642")); err != nil {
				t.Error(err)
			}
		})
		got := log.String()
		if !strings.Contains(got, "from=+*******0100 to=+*******0123") || strings.Contains(got, "5555550") {
			t.Errorf("at %s logged %q, want masked numbers", level, got)
		}
		if strings.Contains(got, "913642") != (level == slog.LevelDebug) {
			t.Errorf("at %s logged %q, want the text only at debug", level, got)
		}
	}
}

func TestAlwaysTo(t *testing.T) {
	texts := &smstest.Fake{}
	run := app(t, map[string]string{"SMS_ALWAYS_TO": "+1 555 555 0199"}, func(c *sms.Config) { c.Transport = texts })
	run(func(ctx context.Context) {
		if err := sms.To(phone).Send(ctx, sms.Text("Hi")); err != nil {
			t.Error(err)
		}
	})
	smstest.AssertSent(t, texts, "+15555550199")
}

func TestConfig(t *testing.T) {
	const twilioURL = "twilio://AC00000000000000000000000000000000:hunter2@default"
	for name, tt := range map[string]struct {
		env  map[string]string
		want string // of the error, "" for none
	}{
		"nothing":            {nil, ""},
		"empty driver":       {map[string]string{"SMS_DRIVER": ""}, ""},
		"telnyx":             {map[string]string{"SMS_DRIVER": "telnyx", "SMS_URL": "telnyx://KEY@default"}, ""},
		"twilio":             {map[string]string{"SMS_DRIVER": "twilio", "SMS_URL": twilioURL}, ""},
		"no URL":             {map[string]string{"SMS_DRIVER": "telnyx"}, "SMS_URL: telnyx: invalid URL: use telnyx://KEY@default"},
		"URL of another":     {map[string]string{"SMS_DRIVER": "telnyx", "SMS_URL": twilioURL}, "SMS_URL: telnyx: invalid URL"},
		"unknown driver":     {map[string]string{"SMS_DRIVER": "telnix://hunter2"}, "SMS_DRIVER is an unknown driver (available: log, telnyx, twilio)"},
		"bad from":           {map[string]string{"SMS_FROM": "+555"}, "SMS_FROM must be a number with its country code"},
		"from without +":     {map[string]string{"SMS_FROM": "1 (555) 555-0100"}, "SMS_FROM must be a number with its country code"},
		"short code":         {map[string]string{"SMS_FROM": "12345678"}, ""},
		"sender ID":          {map[string]string{"SMS_FROM": "Acme 123456789"}, ""},
		"bad always to":      {map[string]string{"SMS_ALWAYS_TO": "555-0123"}, "SMS_ALWAYS_TO must be a phone number"},
		"negative timeout":   {map[string]string{"SMS_TIMEOUT": "-1s"}, "SMS_TIMEOUT must not be negative"},
		"sender":             {map[string]string{"SMS_SENDERS": "alerts", "SMS_ALERTS_DRIVER": "log"}, ""},
		"sender, no driver":  {map[string]string{"SMS_SENDERS": "alerts"}, "SMS_ALERTS_DRIVER is not set"},
		"sender, bad URL":    {map[string]string{"SMS_SENDERS": "alerts", "SMS_ALERTS_DRIVER": "twilio", "SMS_ALERTS_URL": "twilio://hunter2"}, "SMS_ALERTS_URL: twilio: invalid URL"},
		"sender name":        {map[string]string{"SMS_SENDERS": "on-call"}, `sender name "on-call"`},
		"everything at once": {map[string]string{"SMS_FROM": "+555", "SMS_SENDERS": "alerts"}, "SMS_ALERTS_DRIVER"},
	} {
		t.Run(name, func(t *testing.T) {
			a, err := origo.New(origo.Options[core.App]{
				Env: origo.NewEnv(tt.env),
				Configure: func(cfg *origo.Config, _ *origo.Env) {
					origo.Section[sms.Config](cfg).Drivers = []sms.Driver{telnyx.Driver, twilio.Driver}
				},
			})
			if err == nil {
				defer func() { _ = a.Close(t.Context()) }()
			}
			switch {
			case (err == nil) != (tt.want == ""):
				t.Errorf("New = %v, want %q", err, tt.want)
			case err != nil && (!strings.Contains(err.Error(), tt.want) || strings.Contains(err.Error(), "hunter2")):
				t.Errorf("New = %v, want %q without the secret", err, tt.want)
			}
		})
	}
}

// closer is a transport that a driver opened.
type closer struct {
	sms.Transport
	closed *int
}

func (c closer) Close() error { *c.closed++; return nil }

func TestDriver(t *testing.T) {
	opened, closed := []string{}, 0
	driver := sms.Driver{
		Name: "own",
		Open: func(url string) (sms.Transport, error) {
			opened = append(opened, url)
			if url == "own://bad" {
				return nil, errors.New("own: refused")
			}
			return closer{&smstest.Fake{}, &closed}, nil
		},
		Deploy: func(string) []string { return []string{"sends in clear text"} },
	}
	start := func(env map[string]string) error {
		a, err := origo.New(origo.Options[core.App]{
			Env:       origo.NewEnv(env),
			Configure: func(cfg *origo.Config, _ *origo.Env) { origo.Section[sms.Config](cfg).Drivers = []sms.Driver{driver} },
		})
		if err != nil {
			return err
		}
		return a.Close(t.Context())
	}
	env := map[string]string{"SMS_DRIVER": "own", "SMS_URL": "own://a", "SMS_SENDERS": "b", "SMS_B_DRIVER": "own", "SMS_B_URL": "own://b"}
	if err := start(env); err != nil || closed != 2 || strings.Join(opened, " ") != "own://a own://b" {
		t.Errorf("New and Close = %v, opened %q, closed %d", err, opened, closed)
	}
	env["SMS_B_URL"] = "own://bad"
	if err := start(env); err == nil || !strings.Contains(err.Error(), "sender b: own: refused") || closed != 3 {
		t.Errorf("New = %v, closed %d, want the default sender closed too", err, closed)
	}
	env["SMS_B_URL"] = ""
	if err := start(env); err == nil || !strings.Contains(err.Error(), "SMS_B_URL is not set") {
		t.Errorf("New = %v", err)
	}
}

func TestInspection(t *testing.T) {
	builtin := func(env map[string]string, command string) string {
		var out bytes.Buffer
		_, code := origo.Builtin(origo.Options[core.App]{
			Env: origo.NewEnv(env),
			Configure: func(cfg *origo.Config, _ *origo.Env) {
				origo.Section[sms.Config](cfg).Drivers = []sms.Driver{telnyx.Driver, {
					Name:   "own",
					Open:   func(string) (sms.Transport, error) { return &smstest.Fake{}, nil },
					Deploy: func(string) []string { return []string{"sends in clear text"} },
				}}
			},
		}, []string{command}, &out, &out)
		if code != 0 {
			t.Errorf("%s = %d", command, code)
		}
		return out.String()
	}
	telnyxEnv := map[string]string{"SMS_DRIVER": "telnyx", "SMS_URL": "telnyx://hunter2@default"}
	for _, tt := range []struct {
		env     map[string]string
		command string
		want    []string
		not     string
	}{
		{map[string]string{"SMS_ALWAYS_TO": phone}, "deploy:check", []string{"SMS_DRIVER uses the log driver", "SMS_ALWAYS_TO is set"}, "0123"},
		{telnyxEnv, "deploy:check", []string{"SMS_FROM is not set"}, "hunter2"},
		{map[string]string{"SMS_DRIVER": "telnyx", "SMS_URL": "telnyx://hunter2@default", "SMS_FROM": phone}, "deploy:check", nil, "SMS_"},
		{map[string]string{"SMS_DRIVER": "telnyx", "SMS_URL": "telnyx://hunter2@default?profile=40017f8e-49bd-4f6a-a7a2-9c1b5d7a2f61"}, "deploy:check", nil, "SMS_"},
		{map[string]string{"SMS_SENDERS": "alerts", "SMS_ALERTS_DRIVER": "telnyx", "SMS_ALERTS_URL": "telnyx://hunter2@default"}, "deploy:check", []string{"SMS_ALERTS_FROM is not set"}, "hunter2"},
		{map[string]string{"SMS_SENDERS": "alerts", "SMS_ALERTS_DRIVER": "own", "SMS_ALERTS_URL": "own://hunter2"}, "deploy:check", []string{"SMS_ALERTS_DRIVER: sends in clear text"}, "hunter2"},
		{map[string]string{"SMS_SENDERS": "alerts", "SMS_ALERTS_DRIVER": "telnyx", "SMS_ALERTS_URL": "telnyx://hunter2@default"}, "about", []string{"log (senders: alerts)"}, "hunter2"},
		{telnyxEnv, "about", []string{"telnyx"}, "hunter2"},
	} {
		out := builtin(tt.env, tt.command)
		for _, want := range tt.want {
			if !strings.Contains(out, want) {
				t.Errorf("%s of %v lacks %q:\n%s", tt.command, tt.env, want, out)
			}
		}
		if strings.Contains(out, tt.not) {
			t.Errorf("%s of %v holds %q:\n%s", tt.command, tt.env, tt.not, out)
		}
	}
}

// transaction stands for db.Transaction, which sms does not import.
type transaction struct{ deferred []func(context.Context) error }

func (x *transaction) Defer(_ context.Context, fn func(context.Context) error) error {
	x.deferred = append(x.deferred, fn)
	return nil
}

func (x *transaction) commit(ctx context.Context) error {
	var errs []error
	for _, fn := range x.deferred {
		errs = append(errs, fn(ctx))
	}
	return errors.Join(errs...)
}

// queued is a text that asks for the queue.
type queued string

func (q queued) Text() string    { return string(q) }
func (queued) ShouldQueue() bool { return true }

func TestQueueWithoutTheQueueChannel(t *testing.T) {
	var sent []sms.Message
	var failure error
	run := app(t, nil, func(c *sms.Config) {
		c.Transport = transportFunc(func(_ context.Context, m sms.Message) error {
			if failure == nil {
				sent = append(sent, m)
			}
			return failure
		})
	})
	run(func(ctx context.Context) {
		if err := sms.To(phone).Send(ctx, queued("at once")); err != nil || len(sent) != 1 {
			t.Errorf("Send = %v, sent %v", err, sent)
		}
		tx := &transaction{}
		if err := sms.To(phone).Send(commit.With(ctx, tx), queued("after the commit")); err != nil || len(sent) != 1 {
			t.Errorf("Send in a transaction = %v, sent %v before the commit", err, sent)
		}
		if err := tx.commit(ctx); err != nil || len(sent) != 2 || sent[1].Text != "after the commit" {
			t.Errorf("commit = %v, sent %v", err, sent)
		}
		if err := sms.To(phone).SendNow(commit.With(ctx, &transaction{}), queued("now")); err != nil || len(sent) != 3 {
			t.Errorf("SendNow in a transaction = %v, sent %v", err, sent)
		}
		if err := sms.To(phone).Send(ctx, nil); !errors.Is(err, sms.ErrInvalidMessage) {
			t.Errorf("Send of nil = %v", err)
		}
		failure = errors.New("down")
		if err := sms.To(phone).Send(ctx, queued("Hi")); !errors.Is(err, failure) {
			t.Errorf("Send with the provider down = %v", err)
		}
	})
}

func TestTheFakeRecordsQueuedMessagesAfterTheCommit(t *testing.T) {
	texts := &smstest.Fake{}
	run := app(t, nil, func(c *sms.Config) { c.Transport = texts })
	run(func(ctx context.Context) {
		tx := &transaction{}
		if err := sms.To(phone).Delay(time.Hour).Send(commit.With(ctx, tx), queued("Hi")); err != nil {
			t.Error(err)
		}
		smstest.AssertNothingSent(t, texts)
		if err := tx.commit(ctx); err != nil {
			t.Error(err)
		}
	})
	smstest.AssertQueued(t, texts, phone, func(m sms.Message) bool { return m.Text == "Hi" && m.ID != "" })
	run(func(ctx context.Context) {
		if err := errors.Join(sms.To(phone).Delay(time.Minute).Send(ctx, sms.Text("later")), sms.To(phone).Delay(time.Minute).SendNow(ctx, queued("now")), sms.To(phone).Send(ctx, sms.Text("plain"))); err != nil {
			t.Error(err)
		}
	})
	smstest.AssertQueuedCount(t, texts, 2)
	smstest.AssertSentCount(t, texts, 2)
	if d := texts.Queued()[0].Delay; d != time.Hour {
		t.Errorf("delay = %s", d)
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
	if err == nil || !strings.Contains(err.Error(), "sms.deliver") {
		t.Errorf("New = %v, want an error, since Send would send inline", err)
	}
}

// The queue is stood in for by internal/job, which origo/queue sets: its job runs as a
// command on HTTP, with the JSON that the jobs table would hold.
func TestQueueDispatchesTheJob(t *testing.T) {
	bind, dispatch := job.Bind, job.Dispatch
	defer func() { job.Bind, job.Dispatch = bind, dispatch }()
	var options job.Options
	job.Bind = func(app *core.App, name string, o job.Options) (*core.App, error) {
		options = o
		return app.HTTP("POST /" + name), nil
	}
	var stored any
	job.Dispatch = func(_ context.Context, name string, in any, delay time.Duration) error {
		if name != "sms.deliver" || delay != time.Minute {
			t.Errorf("dispatched %q after %s", name, delay)
		}
		stored = in
		return nil
	}

	var attempts []sms.Message
	c := origotest.New(t, origo.Options[core.App]{
		Env:    origo.NewEnv(map[string]string{"SMS_QUEUE": "texts", "SMS_SENDERS": "alerts", "SMS_ALERTS_DRIVER": "log", "SMS_ALWAYS_TO": "+15555550199"}),
		Config: origo.Config{Channels: []core.Channel{web.New(web.Config{})}},
		Configure: func(cfg *origo.Config, _ *origo.Env) {
			c := origo.Section[sms.Config](cfg)
			c.Senders["alerts"] = sms.SenderConfig{Transport: transportFunc(func(_ context.Context, m sms.Message) error {
				attempts = append(attempts, m)
				return nil
			})}
		},
		Register: func(a *core.App) {
			a.HTTP("POST /ship").Command(func(ctx context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
				err := sms.Use("alerts").To(phone).From("Acme").Delay(time.Minute).Send(ctx, queued("Your order has shipped"))
				return core.NoOutput{}, err
			})
		},
	})
	c.HTTP("POST /ship").OK()
	if options.Attempts != 3 || options.Queue != "texts" || len(attempts) != 0 {
		t.Fatalf("job options = %+v, %d attempts before the worker", options, len(attempts))
	}
	for range 2 {
		c.HTTP("POST /sms.deliver", origotest.JSON(stored)).OK()
	}
	if len(attempts) != 2 || attempts[0] != attempts[1] {
		t.Fatalf("attempts = %v, want two with the same ID", attempts)
	}
	m := attempts[0]
	if want := (sms.Message{ID: m.ID, From: "Acme", To: "+15555550199", Text: "Your order has shipped"}); m != want || m.ID == "" {
		t.Errorf("delivered %+v, want %+v", m, want)
	}
}
