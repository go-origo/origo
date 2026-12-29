package mail_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/mail"
	"github.com/go-origo/origo/mail/mailtest"
	origotest "github.com/go-origo/origo/testing"
)

func run(t *testing.T, configure func(*mail.Config), f func(context.Context)) error {
	t.Helper()
	return runIn(t, "", configure, f)
}

// runIn is run with this APP_ENV.
func runIn(t *testing.T, appEnv string, configure func(*mail.Config), f func(context.Context)) error {
	t.Helper()
	var cmd *core.Command[core.NoInput, core.NoOutput]
	app, err := origo.New(origo.Options[core.App]{Env: origo.NewEnv(map[string]string{"APP_ENV": appEnv}), Configure: func(cfg *origo.Config, _ *origo.Env) { configure(origo.Section[mail.Config](cfg)) }, Register: func(a *core.App) {
		cmd = a.Command(func(ctx context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
			f(ctx)
			return core.NoOutput{}, nil
		})
	}})
	if err != nil {
		return err
	}
	defer func() { _ = app.Close(t.Context()) }()
	_, err = cmd.Call(t.Context(), core.NoInput{})
	return err
}
func valid() mail.Message {
	return mail.Message{From: mail.Addr("from@example.com"), To: []mail.Address{mail.Addr("to@example.com")}, Text: "hello"}
}
func TestValidation(t *testing.T) {
	tests := []struct {
		name string
		edit func(*mail.Message)
		want error
	}{
		{"from", func(m *mail.Message) { m.From = mail.Address{} }, mail.ErrMissingFrom},
		{"recipients", func(m *mail.Message) { m.To = nil }, mail.ErrNoRecipients},
		{"body", func(m *mail.Message) { m.Text = "" }, mail.ErrInvalidMessage},
		{"subject injection", func(m *mail.Message) { m.Subject = "x\r\ny" }, mail.ErrInvalidMessage},
		{"address injection", func(m *mail.Message) { m.To[0].Email = "a@example.com\x00" }, mail.ErrInvalidMessage},
		{"reserved header", func(m *mail.Message) { m.Headers = map[string]string{"Bcc": "x"} }, mail.ErrInvalidMessage},
		{"header injection", func(m *mail.Message) { m.Headers = map[string]string{"X-Test": "x\ny"} }, mail.ErrInvalidMessage},
		{"ID", func(m *mail.Message) { m.ID = "a b" }, mail.ErrInvalidMessage},
		{"ID as an address", func(m *mail.Message) { m.ID = "a@b>" }, mail.ErrInvalidMessage},
		{"long ID", func(m *mail.Message) { m.ID = strings.Repeat("a", 257) }, mail.ErrInvalidMessage},
		{"filename", func(m *mail.Message) { m.Attachments = []mail.Attachment{mail.AttachBytes("../x", "text/plain", nil)} }, mail.ErrInvalidMessage},
		{"content type", func(m *mail.Message) { m.Attachments = []mail.Attachment{mail.AttachBytes("x", "bad type;=", nil)} }, mail.ErrInvalidMessage},
		{"size", func(m *mail.Message) { m.Attachments = []mail.Attachment{mail.AttachBytes("x", "", []byte("abc"))} }, mail.ErrAttachmentTooLarge},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := mailtest.New()
			err := run(t, func(c *mail.Config) { c.Transport = f; c.MaxAttachmentBytes = 2 }, func(ctx context.Context) {
				m := valid()
				tt.edit(&m)
				if err := mail.Send(ctx, m); !errors.Is(err, tt.want) {
					t.Errorf("got %v, want %v", err, tt.want)
				}
			})
			if err != nil {
				t.Fatal(err)
			}
			mailtest.AssertNothingSent(t, f)
		})
	}
}

// temporary is an error of a driver that knows that a retry can help.
type temporary struct{}

func (temporary) Error() string   { return "temporary" }
func (temporary) Permanent() bool { return false }

// asksToWait is an error of a Transport that has its own wait.
type asksToWait time.Duration

func (asksToWait) Error() string               { return "wait" }
func (w asksToWait) RetryAfter() time.Duration { return time.Duration(w) }

func TestRetryAfter(t *testing.T) {
	limited := func(wait time.Duration) error {
		return &mail.Error{Kind: mail.ErrDelivery, Err: mail.ErrRateLimited, Wait: wait}
	}
	down := &mail.Error{Kind: mail.ErrDelivery, Err: errors.New("connection refused")}
	rejected := &mail.Error{Kind: mail.ErrDelivery, Err: mail.ErrRejected}
	for name, tt := range map[string]struct {
		mailers []error // of a failover, when there is more than one
		want    time.Duration
	}{
		"rate limit":           {[]error{limited(time.Hour)}, time.Hour},
		"no Retry-After":       {[]error{limited(0)}, 0},
		"negative":             {[]error{limited(-time.Hour)}, 0},
		"not a rate limit":     {[]error{&mail.Error{Kind: mail.ErrDelivery, Wait: time.Hour}}, 0},
		"of the cause":         {[]error{&mail.Error{Kind: mail.ErrDelivery, Err: asksToWait(time.Hour)}}, time.Hour},
		"over the cause":       {[]error{&mail.Error{Kind: mail.ErrDelivery, Err: errors.Join(mail.ErrRateLimited, asksToWait(0)), Wait: time.Hour}}, time.Hour},
		"the first to be free": {[]error{limited(time.Hour), limited(time.Minute)}, time.Minute},
		"the only that may":    {[]error{rejected, limited(time.Hour)}, time.Hour},
		"another may work now": {[]error{limited(time.Hour), down}, 0},
		"every one refuses":    {[]error{rejected, rejected}, 0},
	} {
		t.Run(name, func(t *testing.T) {
			sent := sendFailing(t, tt.mailers)
			if e, ok := errors.AsType[*mail.Error](sent); !ok || e.RetryAfter() != tt.want {
				t.Errorf("RetryAfter of %v, want %s", sent, tt.want)
			}
		})
	}
}

// sendFailing sends a message through a mailer that fails, or a failover of several.
func sendFailing(t *testing.T, mailers []error) (sent error) {
	t.Helper()
	err := run(t, func(c *mail.Config) {
		c.Mailers = map[string]mail.MailerConfig{}
		for i, failure := range mailers {
			name := fmt.Sprintf("m%d", i)
			c.Mailers[name] = mail.MailerConfig{Transport: transportFunc(func(context.Context, mail.Message) error { return failure })}
			c.Failover = append(c.Failover, name)
		}
		c.Driver = mail.Failover
		if len(mailers) == 1 {
			c.Transport = c.Mailers["m0"].Transport
		}
	}, func(ctx context.Context) { sent = mail.Send(ctx, valid()) })
	if err != nil {
		t.Fatal(err)
	}
	return sent
}

func TestPermanent(t *testing.T) {
	provider := func(kind error) error { return &mail.Error{Kind: mail.ErrDelivery, Err: kind} }
	down := provider(errors.New("connection refused"))
	for name, tt := range map[string]struct {
		mailers []error // of a failover, when there is more than one
		want    bool
	}{
		"rejected":         {[]error{provider(errors.Join(mail.ErrRejected, errors.New("550 no such user")))}, true},
		"credentials":      {[]error{provider(mail.ErrUnauthorized)}, true},
		"invalid":          {[]error{&mail.Error{Kind: mail.ErrInvalidMessage}}, true},
		"down":             {[]error{down}, false},
		"rate limit":       {[]error{provider(mail.ErrRateLimited)}, false},
		"conflict":         {[]error{provider(mail.ErrIdempotencyConflict)}, false},
		"every mailer":     {[]error{provider(mail.ErrRejected), provider(mail.ErrUnauthorized)}, true},
		"one may work":     {[]error{provider(mail.ErrRejected), down}, false},
		"one is a timeout": {[]error{provider(mail.ErrRejected), context.DeadlineExceeded}, false},
		"cause may work":   {[]error{provider(errors.Join(mail.ErrUnauthorized, temporary{}))}, false},
		"one cause may":    {[]error{provider(mail.ErrRejected), provider(errors.Join(mail.ErrUnauthorized, temporary{}))}, false},
	} {
		t.Run(name, func(t *testing.T) {
			sent := sendFailing(t, tt.mailers)
			if e, ok := errors.AsType[*mail.Error](sent); !ok || e.Permanent() != tt.want {
				t.Errorf("Permanent of %v = %v, want %v", sent, !tt.want, tt.want)
			}
		})
	}
}

func TestAlwaysToAndNamed(t *testing.T) {
	f := mailtest.New()
	err := run(t, func(c *mail.Config) {
		c.Transport = f
		c.AlwaysTo = mail.Addr("test@example.com")
		c.Mailers = map[string]mail.MailerConfig{"secondary": {Transport: f.For("secondary")}}
	}, func(ctx context.Context) {
		m := valid()
		m.Cc = []mail.Address{mail.Addr("cc@example.com")}
		m.Bcc = []mail.Address{mail.Addr("bcc@example.com")}
		if err := mail.Use("secondary").Send(ctx, m); err != nil {
			t.Fatal(err)
		}
		if err := mail.Use("missing").Send(ctx, m); !errors.Is(err, mail.ErrUnknownMailer) {
			t.Fatalf("unknown: %v", err)
		}
		m.To = nil
		m.Cc = nil
		m.Bcc = nil
		if err := mail.Send(ctx, m); !errors.Is(err, mail.ErrNoRecipients) {
			t.Fatalf("empty: %v", err)
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	got := f.Messages()
	if len(got) != 1 || got[0].Mailer != "secondary" || !got[0].Message.HasTo("test@example.com") || len(got[0].Message.Cc)+len(got[0].Message.Bcc) != 0 {
		t.Fatalf("got %+v", got)
	}
}
func TestRenderAndAttachments(t *testing.T) {
	fsys := fstest.MapFS{"welcome.html": {Data: []byte("Hello {{.}}")}, "welcome.txt": {Data: []byte("Hello {{.}}")}, "file.txt": {Data: []byte("content")}}
	r, err := mail.RenderFS(fsys, "welcome", "<Ada>")
	if err != nil || r.HTML != "Hello &lt;Ada&gt;" || r.Text != "Hello <Ada>" {
		t.Fatalf("render: %+v %v", r, err)
	}
	if _, err := mail.RenderFS(fsys, "missing", nil); !errors.Is(err, mail.ErrTemplate) {
		t.Fatal(err)
	}
	a, err := mail.AttachFS(fsys, "file.txt", "", "text/plain")
	if err != nil || a.Filename != "file.txt" || string(a.Data) != "content" {
		t.Fatalf("attachment: %+v %v", a, err)
	}
	err = run(t, func(c *mail.Config) { c.Templates = fsys }, func(ctx context.Context) {
		r, err := mail.Render(ctx, "welcome", "<Ada>")
		if err != nil || !strings.Contains(r.HTML, "&lt;Ada&gt;") {
			t.Errorf("render: %+v %v", r, err)
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	err = run(t, func(c *mail.Config) { c.Templates = fstest.MapFS{"bad.html": {Data: []byte("{{")}} }, func(context.Context) {})
	if !errors.Is(err, mail.ErrTemplate) {
		t.Fatalf("bad template: %v", err)
	}
}
func TestOutsideApp(t *testing.T) {
	if err := mail.Send(context.Background(), valid()); err == nil {
		t.Fatal("send outside app succeeded")
	}
}

type userAddress struct{ email string }

func (u userAddress) MailAddress() mail.Address { return mail.NamedAddr("User", u.email) }

func TestPendingCopies(t *testing.T) {
	f := mailtest.New()
	err := run(t, func(c *mail.Config) {
		c.Transport = f
		c.Mailers = map[string]mail.MailerConfig{"secondary": {Transport: f.For("secondary")}}
	}, func(ctx context.Context) {
		base := mail.To(userAddress{"base@example.com"}).Cc(mail.Addr("cc@example.com")).Bcc(mail.Addr("bcc@example.com"))
		extended := base.To(mail.Addr("extra@example.com")).Cc(mail.Addr("extra-cc@example.com")).Bcc(mail.Addr("extra-bcc@example.com")).Use("secondary")
		m := valid()
		m.To = nil
		if err := extended.Send(ctx, m); err != nil {
			t.Fatal(err)
		}
		if err := base.Send(ctx, m); err != nil {
			t.Fatal(err)
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	got := f.Messages()
	if len(got) != 2 {
		t.Fatalf("got %d", len(got))
	}
	a, b := got[0], got[1]
	if a.Mailer != "secondary" || b.Mailer != "" || len(a.Message.To) != 2 || len(a.Message.Cc) != 2 || len(a.Message.Bcc) != 2 || len(b.Message.To) != 1 || len(b.Message.Cc) != 1 || len(b.Message.Bcc) != 1 || b.Message.To[0].Name != "User" {
		t.Fatalf("builder copies: %+v", got)
	}
}

type transportFunc func(context.Context, mail.Message) error

func (f transportFunc) Send(ctx context.Context, m mail.Message) error { return f(ctx, m) }

func TestFailover(t *testing.T) {
	for _, tc := range []struct {
		name   string
		first  error
		second error
		want   error
		calls  int
	}{
		{"retry", errors.New("offline"), nil, nil, 1},
		{"invalid", mail.ErrInvalidMessage, nil, mail.ErrInvalidMessage, 0},
		{"all fail", errors.New("offline"), errors.New("unavailable"), mail.ErrDelivery, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			err := run(t, func(c *mail.Config) {
				c.Driver = mail.Failover
				c.Failover = []string{"primary", "secondary"}
				c.Mailers = map[string]mail.MailerConfig{
					"primary":   {Transport: transportFunc(func(context.Context, mail.Message) error { return tc.first })},
					"secondary": {Transport: transportFunc(func(context.Context, mail.Message) error { calls++; return tc.second })},
				}
			}, func(ctx context.Context) {
				if err := mail.Send(ctx, valid()); !errors.Is(err, tc.want) {
					t.Errorf("got %v want %v", err, tc.want)
				}
			})
			if err != nil {
				t.Fatal(err)
			}
			if calls != tc.calls {
				t.Fatalf("secondary calls %d, want %d", calls, tc.calls)
			}
		})
	}
	for _, tc := range []struct {
		name    string
		mailers map[string]mail.MailerConfig
	}{
		{"unknown", map[string]mail.MailerConfig{"a": {Driver: mail.Failover, Failover: []string{"missing"}}}},
		{"cycle", map[string]mail.MailerConfig{"a": {Driver: mail.Failover, Failover: []string{"b"}}, "b": {Driver: mail.Failover, Failover: []string{"a"}}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opened := false
			err := run(t, func(c *mail.Config) {
				c.Mailers = tc.mailers
				c.Driver = "probe"
				c.URL = "probe"
				c.Drivers = []mail.Driver{{Name: "probe", Open: func(string) (mail.Transport, error) { opened = true; return nil, nil }}}
			}, func(context.Context) {})
			if err == nil || opened {
				t.Fatalf("validation error %v, opened %v", err, opened)
			}
		})
	}
}

func TestNamedMailersEnv(t *testing.T) {
	f := mailtest.New()
	var opened []string
	o := origo.Options[core.App]{Env: origo.NewEnv(map[string]string{"MAIL_MAILERS": "primary,chain", "MAIL_PRIMARY_DRIVER": "capture", "MAIL_PRIMARY_URL": "custom://endpoint", "MAIL_CHAIN_DRIVER": "failover", "MAIL_CHAIN_FAILOVER": "primary"}), Configure: func(cfg *origo.Config, _ *origo.Env) {
		c := origo.Section[mail.Config](cfg)
		c.Drivers = []mail.Driver{{Name: "capture", Open: func(url string) (mail.Transport, error) { opened = append(opened, url); return f, nil }}}
	}}
	var cmd *core.Command[core.NoInput, core.NoOutput]
	o.Register = func(a *core.App) {
		cmd = a.Command(func(ctx context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
			if err := mail.Use("chain").Send(ctx, valid()); err != nil {
				t.Error(err)
			}
			if err := mail.Use("unknown").Send(ctx, valid()); !errors.Is(err, mail.ErrUnknownMailer) {
				t.Errorf("unknown: %v", err)
			}
			return core.NoOutput{}, nil
		})
	}
	app, err := origo.New(o)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = app.Close(t.Context()) }()
	if _, err = cmd.Call(t.Context(), core.NoInput{}); err != nil {
		t.Fatal(err)
	}
	if len(opened) != 1 || opened[0] != "custom://endpoint" {
		t.Fatalf("opened: %v", opened)
	}
	mailtest.AssertSentCount(t, f, 1)
}

func TestLogPrivacy(t *testing.T) {
	var buf bytes.Buffer
	err := run(t, func(c *mail.Config) { c.Logger = slog.New(slog.NewJSONHandler(&buf, nil)) }, func(ctx context.Context) {
		m := valid()
		m.Bcc = []mail.Address{mail.Addr("secret@example.com")}
		m.Subject = "subject"
		if err := mail.Send(ctx, m); err != nil {
			t.Fatal(err)
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	out := buf.String()
	for _, s := range []string{`"bcc_count":1`, `"from":"from@example.com"`, `"subject":"subject"`} {
		if !strings.Contains(out, s) {
			t.Errorf("missing %s: %s", s, out)
		}
	}
	if strings.Contains(out, "secret@example.com") {
		t.Errorf("leaked the Bcc address: %s", out)
	}
}

type closingTransport struct{ closed int }

func (*closingTransport) Send(context.Context, mail.Message) error { return nil }
func (c *closingTransport) Close() error                           { c.closed++; return nil }

func TestModuleInspectionAndStop(t *testing.T) {
	builtin := func(vars map[string]string, args ...string) (int, string) {
		t.Helper()
		var out, errOut bytes.Buffer
		_, code := origo.Builtin(origo.Options[core.App]{Env: origo.NewEnv(vars)}, args, &out, &errOut)
		return code, out.String() + errOut.String()
	}
	code, out := builtin(map[string]string{"MAIL_ALWAYS_TO": "staging@example.com"}, "deploy:check")
	if code != 0 {
		t.Fatal(out)
	}
	for _, s := range []string{"MAIL_FROM_ADDRESS", "MAIL_ALWAYS_TO", "log driver"} {
		if !strings.Contains(out, s) {
			t.Errorf("missing %q: %s", s, out)
		}
	}
	for _, tc := range []struct{ url, want string }{{"smtp://user:supersecret@smtp.example.com:25?tls=none", "disables SMTP TLS"}, {"smtp://user:supersecret@localhost:25", "loopback SMTP"}} {
		code, out = builtin(map[string]string{"MAIL_DRIVER": "smtp", "MAIL_URL": tc.url}, "deploy:check")
		if code != 0 || !strings.Contains(out, tc.want) || strings.Contains(out, "supersecret") {
			t.Errorf("deploy: %d %s", code, out)
		}
	}
	var out2, errOut2 bytes.Buffer
	_, code = origo.Builtin(origo.Options[core.App]{
		Env: origo.NewEnv(map[string]string{"MAIL_MAILERS": "api", "MAIL_API_DRIVER": "probe", "MAIL_API_URL": "probe://supersecret"}),
		Configure: func(cfg *origo.Config, _ *origo.Env) {
			origo.Section[mail.Config](cfg).Drivers = []mail.Driver{{
				Name:   "probe",
				Open:   func(string) (mail.Transport, error) { return mailtest.New(), nil },
				Deploy: func(string) []string { return []string{"probe endpoint is clear text"} },
			}}
		},
	}, []string{"deploy:check"}, &out2, &errOut2)
	if out := out2.String() + errOut2.String(); code != 0 || !strings.Contains(out, "MAIL_API_DRIVER: probe endpoint is clear text") || strings.Contains(out, "supersecret") {
		t.Errorf("driver deploy hook: %d %s", code, out)
	}
	code, out = builtin(map[string]string{"MAIL_DRIVER": "smtp", "MAIL_URL": "smtp://user:supersecret@smtp.example.com:25", "MAIL_MAILERS": "secondary", "MAIL_SECONDARY_DRIVER": "log"}, "about")
	if code != 0 || !strings.Contains(out, "smtp.example.com") || !strings.Contains(out, "secondary") || strings.Contains(out, "supersecret") {
		t.Errorf("about: %d %s", code, out)
	}
	tr := &closingTransport{}
	app, err := origo.New(origo.Options[core.App]{Env: origo.NewEnv(nil), Configure: func(cfg *origo.Config, _ *origo.Env) {
		c := origo.Section[mail.Config](cfg)
		c.Driver = "closer"
		c.URL = "present"
		c.Drivers = []mail.Driver{{Name: "closer", Open: func(string) (mail.Transport, error) { return tr, nil }}}
	}})
	if err != nil {
		t.Fatal(err)
	}
	if err := app.Close(t.Context()); err != nil {
		t.Fatal(err)
	}
	if tr.closed != 1 {
		t.Fatalf("closed %d times", tr.closed)
	}
}

func TestAppClock(t *testing.T) {
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	clock := origotest.FreezeTime(at)
	var got []time.Time
	var cmd *core.Command[core.NoInput, core.NoOutput]
	opts := origo.Options[core.App]{Env: origo.NewEnv(nil), Configure: func(cfg *origo.Config, _ *origo.Env) {
		origo.Section[mail.Config](cfg).Transport = transportFunc(func(ctx context.Context, _ mail.Message) error { got = append(got, core.Now(ctx)); return nil })
	}, Register: func(a *core.App) {
		cmd = a.Command(func(ctx context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
			if err := mail.Send(ctx, valid()); err != nil {
				t.Error(err)
			}
			return core.NoOutput{}, nil
		})
	}}
	origotest.New(t, opts, origotest.WithClock(clock))
	for range 2 {
		if _, err := cmd.Call(t.Context(), core.NoInput{}); err != nil {
			t.Fatal(err)
		}
		clock.Travel(time.Hour)
	}
	if len(got) != 2 || !got[0].Equal(at) || !got[1].Equal(at.Add(time.Hour)) {
		t.Fatal(fmt.Sprint(got))
	}
}

func TestDriverValidate(t *testing.T) {
	for _, tc := range []struct {
		name, url string
		wantErr   bool
	}{
		{"accepted", "probe://ok", false},
		{"rejected", "probe://bad", true},
		{"empty", "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opened := false
			d := mail.Driver{
				Name: "probe",
				Open: func(string) (mail.Transport, error) { opened = true; return mailtest.New(), nil },
				Validate: func(url string) error {
					if url != "probe://ok" {
						return errors.New("probe: bad URL")
					}
					return nil
				},
			}
			err := run(t, func(c *mail.Config) {
				c.Mailers = map[string]mail.MailerConfig{"api": {Driver: "probe", URL: tc.url}}
				c.Drivers = []mail.Driver{d}
			}, func(context.Context) {})
			if (err != nil) != tc.wantErr || opened == tc.wantErr {
				t.Fatalf("err %v, opened %v", err, opened)
			}
			if err != nil && strings.Contains(err.Error(), "probe://bad") {
				t.Fatalf("quoted URL: %v", err)
			}
		})
	}
}

func TestEncodeMIME(t *testing.T) {
	m := valid()
	m.Bcc = []mail.Address{mail.Addr("hidden@example.com")}
	m.Attachments = []mail.Attachment{mail.AttachBytes("a.txt", "text/plain", []byte("attached"))}
	raw, err := mail.EncodeMIME(t.Context(), m)
	if err != nil {
		t.Fatal(err)
	}
	s := string(raw)
	for _, want := range []string{"From: <from@example.com>\r\n", "To: <to@example.com>\r\n", "multipart/mixed", "filename=a.txt", "Date: "} {
		if !strings.Contains(s, want) {
			t.Errorf("missing %q", want)
		}
	}
	if strings.Contains(s, "hidden@example.com") {
		t.Error("Bcc leaked into the headers")
	}
	m.Subject = "x\r\nBcc: injected@example.com"
	if _, err := mail.EncodeMIME(t.Context(), m); !errors.Is(err, mail.ErrInvalidMessage) {
		t.Fatalf("injection: %v", err)
	}
}

func TestFailoverProviderErrors(t *testing.T) {
	for _, kind := range []error{mail.ErrUnauthorized, mail.ErrRateLimited, mail.ErrRejected} {
		t.Run(kind.Error(), func(t *testing.T) {
			calls := 0
			err := run(t, func(c *mail.Config) {
				c.Driver = mail.Failover
				c.Failover = []string{"primary", "secondary"}
				c.Mailers = map[string]mail.MailerConfig{
					"primary": {Transport: transportFunc(func(context.Context, mail.Message) error {
						return &mail.Error{Kind: mail.ErrDelivery, Mailer: "primary", Op: "send", Err: kind}
					})},
					"secondary": {Transport: transportFunc(func(context.Context, mail.Message) error { calls++; return nil })},
				}
			}, func(ctx context.Context) {
				if err := mail.Send(ctx, valid()); err != nil {
					t.Error(err)
				}
			})
			if err != nil || calls != 1 {
				t.Fatalf("err %v, secondary calls %d", err, calls)
			}
		})
	}
}

func TestFailoverStops(t *testing.T) {
	for _, kind := range []error{mail.ErrIdempotencyConflict, mail.ErrSuppressed} {
		t.Run(kind.Error(), func(t *testing.T) {
			calls := 0
			var sendErr error
			err := run(t, func(c *mail.Config) {
				c.Driver = mail.Failover
				c.Failover = []string{"primary", "secondary"}
				c.Mailers = map[string]mail.MailerConfig{
					"primary": {Transport: transportFunc(func(context.Context, mail.Message) error {
						return &mail.Error{Kind: mail.ErrDelivery, Mailer: "primary", Op: "send", Err: kind}
					})},
					"secondary": {Transport: transportFunc(func(context.Context, mail.Message) error { calls++; return nil })},
				}
			}, func(ctx context.Context) { sendErr = mail.Send(ctx, valid()) })
			if err != nil || !errors.Is(sendErr, kind) || calls != 0 {
				t.Fatalf("err %v, send %v, secondary calls %d", err, sendErr, calls)
			}
		})
	}
}

// hangingTransport accepts nothing until its ctx ends.
type hangingTransport struct{}

func (hangingTransport) Send(ctx context.Context, _ mail.Message) error {
	<-ctx.Done()
	return ctx.Err()
}

// A mailer that hangs until MAIL_TIMEOUT leaves the next one its own timeout,
// also through a nested failover.
func TestFailoverTimeoutPerMailer(t *testing.T) {
	backup := &mailtest.Fake{}
	var sendErr error
	if err := run(t, func(c *mail.Config) {
		c.Timeout = 50 * time.Millisecond
		c.Driver = mail.Failover
		c.Failover = []string{"nested", "backup"}
		c.Mailers = map[string]mail.MailerConfig{
			"hangs":  {Transport: hangingTransport{}},
			"nested": {Driver: mail.Failover, Failover: []string{"hangs", "hangs"}},
			"backup": {Transport: backup},
		}
	}, func(ctx context.Context) { sendErr = mail.Send(ctx, valid()) }); err != nil {
		t.Fatal(err)
	}
	if sendErr != nil || len(backup.Messages()) != 1 {
		t.Fatalf("error %v, %d backup messages", sendErr, len(backup.Messages()))
	}
}
