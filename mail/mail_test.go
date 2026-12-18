package mail_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/mail"
	"github.com/go-origo/origo/mail/mailtest"
)

func run(t *testing.T, configure func(*mail.Config), f func(context.Context)) error {
	t.Helper()
	var cmd *core.Command[core.NoInput, core.NoOutput]
	app, err := origo.New(origo.Options[core.App]{Env: origo.NewEnv(nil), Configure: func(cfg *origo.Config, _ *origo.Env) { configure(origo.Section[mail.Config](cfg)) }, Routes: func(a *core.App) {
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
