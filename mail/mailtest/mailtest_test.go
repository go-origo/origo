package mailtest_test

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/mail"
	"github.com/go-origo/origo/mail/mailtest"
	origotest "github.com/go-origo/origo/testing"
	"github.com/go-origo/origo/web"
)

type welcome struct{ name string }

func (w welcome) Build(context.Context) (mail.Message, error) { return mail.Message{Text: w.name}, nil }

func TestFake(t *testing.T) {
	f := mailtest.New()
	mailtest.AssertNothingSent(t, f)
	msg := mail.Message{To: []mail.Address{mail.Addr("a@example.com")}, Headers: map[string]string{"X-Test": "original"}, Attachments: []mail.Attachment{{Data: []byte("data")}}}
	errExpected := errors.New("failed")
	f.FailNext(errExpected)
	if err := f.Send(t.Context(), msg); !errors.Is(err, errExpected) {
		t.Fatalf("got %v", err)
	}
	mailtest.AssertNothingSent(t, f)
	if err := f.For("secondary").SendMailable(t.Context(), msg, welcome{"Ada"}); err != nil {
		t.Fatal(err)
	}
	msg.To[0].Email = "changed"
	msg.Headers["X-Test"] = "changed"
	msg.Attachments[0].Data[0] = 'X'
	got := f.Messages()
	if got[0].Mailer != "secondary" || got[0].Message.Headers["X-Test"] != "original" || string(got[0].Message.Attachments[0].Data) != "data" {
		t.Fatalf("unexpected record: %+v", got[0])
	}
	got[0].Message.To[0].Email = "changed"
	mailtest.AssertSent[welcome](t, f, func(w welcome, m mail.Message) bool { return w.name == "Ada" && m.HasTo("a@example.com") })
	mailtest.AssertNotSent[welcome](t, f, func(w welcome, _ mail.Message) bool { return w.name == "Bob" })
	mailtest.AssertSentTo(t, f, "a@example.com")
	mailtest.AssertSentCount(t, f, 1)
	f.Reset()
	mailtest.AssertNothingSent(t, f)
}

// recorder is a testing.TB that keeps the failure of an assertion.
type recorder struct {
	testing.TB
	failed string
}

func (r *recorder) Helper() {}
func (r *recorder) Fatalf(format string, a ...any) {
	r.failed = fmt.Sprintf(format, a...)
	runtime.Goexit()
}

func failure(t *testing.T, f func(testing.TB)) string {
	r := &recorder{TB: t}
	var wg sync.WaitGroup
	wg.Go(func() { f(r) })
	wg.Wait()
	return r.failed
}

func TestQueuedAssertions(t *testing.T) {
	f := mailtest.New()
	q := mail.Queued{Message: mail.Message{To: []mail.Address{mail.Addr("a@example.com")}}}
	if err := f.For("bulk").(mail.QueueRecorder).RecordQueued(t.Context(), q, time.Minute, welcome{"Ada"}); err != nil {
		t.Fatal(err)
	}
	mailtest.AssertQueued[welcome](t, f, func(w welcome, m mail.Message) bool { return w.name == "Ada" && m.HasTo("a@example.com") })
	mailtest.AssertNotQueued[mail.Message](t, f)
	mailtest.AssertQueuedCount(t, f, 1)
	mailtest.AssertSentCount(t, f, 0)
	if got := f.Queued()[0]; got.Mailer != "" || got.Delay != time.Minute {
		t.Errorf("recorded %+v", got)
	}
	for want, assert := range map[string]func(testing.TB){
		"was queued, not sent":                func(t testing.TB) { mailtest.AssertSent[welcome](t, f) },
		"welcome was queued":                  func(t testing.TB) { mailtest.AssertNotQueued[welcome](t, f) },
		"unexpected mailtest_test.welcome":    func(t testing.TB) { mailtest.AssertNotSent[welcome](t, f) },
		"queued 1 messages, want 0":           func(t testing.TB) { mailtest.AssertNothingSent(t, f) },
		"no matching mail.Message was queued": func(t testing.TB) { mailtest.AssertQueued[mail.Message](t, f) },
	} {
		if got := failure(t, assert); !strings.Contains(got, want) {
			t.Errorf("failed with %q, want %q", got, want)
		}
	}
	f.Reset()
	mailtest.AssertNothingSent(t, f)
}

func TestContract(t *testing.T) { mailtest.Run(t, mailtest.New()) }
func TestConcurrent(t *testing.T) {
	f := mailtest.New()
	var wg sync.WaitGroup
	for range 100 {
		wg.Go(func() {
			if err := f.Send(t.Context(), mail.Message{}); err != nil {
				t.Error(err)
			}
			_ = f.Messages()
		})
	}
	wg.Wait()
	mailtest.AssertSentCount(t, f, 100)
}

func TestIsolateHTTP(t *testing.T) {
	original := map[string]mail.MailerConfig{"secondary": {Driver: mail.Log}}
	opts, fake := mailtest.Isolate(origo.Options[core.App]{
		Env: origo.NewEnv(nil), Config: origo.Config{Channels: []core.Channel{web.New(web.Config{})}},
		Configure: func(cfg *origo.Config, _ *origo.Env) {
			c := origo.Section[mail.Config](cfg)
			c.From = mail.Addr("from@example.com")
			c.Mailers = original
		},
		Register: func(a *core.App) {
			a.HTTP("POST /send").Command(func(ctx context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
				msg := mail.Message{To: []mail.Address{mail.Addr("to@example.com")}, Text: "hello"}
				if err := mail.Send(ctx, msg); err != nil {
					t.Error(err)
				}
				if err := mail.Use("secondary").Send(ctx, msg); err != nil {
					t.Error(err)
				}
				return core.NoOutput{}, nil
			})
		},
	})
	client := origotest.New(t, opts)
	client.HTTP("POST /send").OK()
	got := fake.Messages()
	if len(got) != 2 || got[0].Mailer != "" || got[1].Mailer != "secondary" {
		t.Fatalf("messages: %+v", got)
	}
	if original["secondary"].Transport != nil {
		t.Fatal("original mailer map was mutated")
	}
}
