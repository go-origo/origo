// Package queuemail tests queued emails in an app with the queue channel. It is apart from
// the tests of origo/queue, whose apps have no jobs but their own.
package queuemail

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/cli"
	"github.com/go-origo/origo/core"
	db "github.com/go-origo/origo/database"
	"github.com/go-origo/origo/database/dbtest"
	"github.com/go-origo/origo/database/migrate"
	"github.com/go-origo/origo/database/postgres"
	"github.com/go-origo/origo/mail"
	"github.com/go-origo/origo/mail/mailtest"
	"github.com/go-origo/origo/mail/resend"
	"github.com/go-origo/origo/queue"
	"github.com/go-origo/origo/queue/queuetest"
)

type shipped struct{ Order string }

func (shipped) ShouldQueue() bool { return true }

func (m shipped) Build(context.Context) (mail.Message, error) {
	return mail.Message{Subject: "Shipped", Text: m.Order, Attachments: []mail.Attachment{
		mail.AttachBytes("label.bin", "application/octet-stream", []byte{0, 255}),
	}}, nil
}

var customer = mail.NamedAddr("Ada", "ada@example.com")

// provider is a transport that fails with the errors it has left, and then delivers.
type provider struct {
	mu       sync.Mutex
	failures []error
	attempts []mail.Message
	sent     []string
}

func (p *provider) Send(_ context.Context, m mail.Message) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.attempts = append(p.attempts, m)
	if len(p.failures) > 0 {
		err := p.failures[0]
		p.failures = p.failures[1:]
		return err
	}
	p.sent = append(p.sent, m.Text)
	return nil
}

type app struct {
	t   *testing.T
	app *core.App
	run *core.Command[core.NoInput, core.NoOutput]
	f   func(context.Context) error
	out bytes.Buffer
}

func options(env map[string]string, p *provider, routes func(*core.App)) origo.Options[core.App] {
	vars := map[string]string{"MAIL_FROM_ADDRESS": "shop@example.com"}
	for k, v := range env {
		vars[k] = v
	}
	return origo.Options[core.App]{
		Env:    origo.NewEnv(vars),
		Config: origo.Config{Channels: []core.Channel{queue.New()}},
		Configure: func(cfg *origo.Config, _ *origo.Env) {
			origo.Section[mail.Config](cfg).Transport = p
		},
		Routes: routes,
	}
}

func start(t *testing.T, o origo.Options[core.App]) *app {
	t.Helper()
	h := &app{t: t}
	routes := o.Routes
	o.Channels = append(slices.Clip(o.Channels), cli.New(cli.Config{Out: &h.out}))
	o.Routes = func(a *core.App) {
		if routes != nil {
			routes(a)
		}
		h.run = a.Command(func(ctx context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
			return core.NoOutput{}, h.f(ctx)
		})
	}
	var err error
	if h.app, err = origo.New(o); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = h.app.Close(context.Background()) })
	return h
}

// startDB is start with a database that has the tables of the queue.
func startDB(t *testing.T, o origo.Options[core.App]) *app {
	t.Helper()
	dsn := os.Getenv("ORIGO_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("ORIGO_TEST_POSTGRES_DSN is not set")
	}
	o.Env = o.Env.With(map[string]string{"DATABASE_URL": dsn, "QUEUE_POLL_INTERVAL": "100ms"})
	configure := o.Configure
	o.Configure = func(cfg *origo.Config, env *origo.Env) {
		configure(cfg, env)
		origo.Section[db.Config](cfg).Drivers = []db.Driver{postgres.Driver}
	}
	o.Routes = func(a *core.App) {
		if o.Channels != nil {
			queue.Register(a)
		}
	}
	o, _ = dbtest.Isolate(t, o)
	h := start(t, o)
	h.must(func(ctx context.Context) error {
		_, err := migrate.Up(ctx, migrate.Options{Migrations: []migrate.Migration{
			{Name: "2026_01_01_000000_create_queue", Run: queue.Migrate, NoTransaction: true},
		}})
		return err
	})
	return h
}

func (h *app) do(f func(context.Context) error) error {
	h.t.Helper()
	h.f = f
	_, err := h.run.Call(h.t.Context(), core.NoInput{})
	return err
}

func (h *app) must(f func(context.Context) error) {
	h.t.Helper()
	if err := h.do(f); err != nil {
		h.t.Fatal(err)
	}
}

func (h *app) cli(args ...string) string {
	h.t.Helper()
	h.out.Reset()
	if err := h.app.Exec(h.t.Context(), args...); err != nil {
		h.t.Fatal(err)
	}
	return h.out.String()
}

func queueShipped(ctx context.Context, order string) error {
	return mail.To(customer).Send(ctx, shipped{order})
}

func TestQueueJoinsTheTransaction(t *testing.T) {
	boom := errors.New("boom")
	for name, channels := range map[string][]core.Channel{"queue": {queue.New()}, "no queue": nil} {
		t.Run(name, func(t *testing.T) {
			p := &provider{}
			o := options(nil, p, nil)
			o.Channels = channels
			h := startDB(t, o)
			if err := h.do(func(ctx context.Context) error {
				return db.Transaction(ctx, func(ctx context.Context) error {
					return errors.Join(queueShipped(ctx, "rolled back"), boom)
				})
			}); !errors.Is(err, boom) {
				t.Fatal(err)
			}
			h.must(func(ctx context.Context) error {
				return db.Transaction(ctx, func(ctx context.Context) error {
					err := queueShipped(ctx, "committed")
					if len(p.sent) != 0 {
						t.Error("sent before the commit")
					}
					return err
				})
			})
			if channels != nil {
				if len(p.sent) != 0 {
					t.Error("sent by the caller, not by a worker")
				}
				h.cli("queue:work", "--stop-when-empty")
			}
			if !slices.Equal(p.sent, []string{"committed"}) {
				t.Errorf("sent %q", p.sent)
			}
			if m := p.attempts[0]; !m.HasTo(customer.Email) || m.From.Email != "shop@example.com" || !bytes.Equal(m.Attachments[0].Data, []byte{0, 255}) {
				t.Errorf("message = %+v", m)
			}
		})
	}
}

func TestRetryKeepsTheID(t *testing.T) {
	down := &mail.Error{Kind: mail.ErrDelivery, Detail: "provider is down"}
	p := &provider{failures: []error{down, down}}
	h := startDB(t, options(nil, p, nil))
	h.must(func(ctx context.Context) error { return queueShipped(ctx, "42") })
	for _, wait := range []string{"10 seconds", "1 minute"} {
		h.cli("queue:work", "--max-jobs=1")
		h.must(func(ctx context.Context) error {
			res, err := db.Exec(ctx, `UPDATE river_job SET state = 'available', scheduled_at = now()
				WHERE kind = 'mail.deliver' AND state = 'retryable' AND max_attempts = 3
				AND scheduled_at - attempted_at BETWEEN $1::interval - interval '1 second' AND $1::interval + interval '3 seconds'`, wait)
			if err != nil {
				return err
			}
			if n, err := res.RowsAffected(); err != nil || n != 1 {
				t.Errorf("%d jobs wait %s for their next attempt, %v", n, wait, err)
			}
			return nil
		})
	}
	h.cli("queue:work", "--stop-when-empty")
	if len(p.attempts) != 3 || len(p.sent) != 1 {
		t.Fatalf("%d attempts, sent %q", len(p.attempts), p.sent)
	}
	if id := p.attempts[0].ID; id == "" || p.attempts[1].ID != id || p.attempts[2].ID != id {
		t.Errorf("IDs = %q, %q, %q", id, p.attempts[1].ID, p.attempts[2].ID)
	}
}

func TestPermanentFailureIsNotRetried(t *testing.T) {
	p := &provider{failures: []error{&mail.Error{Kind: mail.ErrDelivery, Detail: "unknown recipient", Err: mail.ErrRejected}}}
	h := startDB(t, options(nil, p, nil))
	h.must(func(ctx context.Context) error { return queueShipped(ctx, "42") })
	h.cli("queue:work", "--stop-when-empty")
	if out := h.cli("queue:failed"); !strings.Contains(out, "unknown recipient") || !strings.Contains(out, `"attempts": 1`) || len(p.attempts) != 1 {
		t.Errorf("queue:failed = %s after %d attempts", out, len(p.attempts))
	}
}

// A provider that says how long to wait does not use up the attempts of a bulk send.
func TestRateLimitIsNotAnAttempt(t *testing.T) {
	const limits = 4 // more than the attempts of the job
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if requests.Add(1) <= limits {
			w.Header().Set("Retry-After", "3600")
			w.WriteHeader(http.StatusTooManyRequests)
		}
	}))
	defer srv.Close()
	transport, err := resend.NewTransport("re_test", resend.WithBaseURL(srv.URL))
	if err != nil {
		t.Fatal(err)
	}
	o := options(nil, nil, nil)
	o.Configure = func(cfg *origo.Config, _ *origo.Env) { origo.Section[mail.Config](cfg).Transport = transport }
	h := startDB(t, o)
	var logs bytes.Buffer
	defer slog.SetDefault(slog.Default())
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	h.must(func(ctx context.Context) error { return queueShipped(ctx, "42") })
	for range limits {
		h.cli("queue:work", "--max-jobs=1")
		h.must(func(ctx context.Context) error {
			res, err := db.Exec(ctx, `UPDATE river_job SET state = 'available', scheduled_at = now()
				WHERE kind = 'mail.deliver' AND state = 'scheduled' AND attempt = 0
				AND scheduled_at BETWEEN now() + interval '59 minutes' AND now() + interval '61 minutes'`)
			if err != nil {
				return err
			}
			n, err := res.RowsAffected()
			if err == nil && n != 1 {
				err = fmt.Errorf("%d jobs wait an hour with every attempt left, want 1", n)
			}
			return err
		})
	}
	h.cli("queue:work", "--stop-when-empty")
	if out := h.cli("queue:failed"); requests.Load() != limits+1 || strings.Contains(out, "mail.deliver") {
		t.Errorf("%d requests, queue:failed = %s", requests.Load(), out)
	}
	if n := strings.Count(logs.String(), "wait=1h0m0s error=\"mail (resend) send: Resend rate limit"); n != limits {
		t.Errorf("%d waits are logged, want %d: %s", n, limits, &logs)
	}
}

func TestQueueOfTheJob(t *testing.T) {
	for name, tt := range map[string]struct {
		env        map[string]string
		want, fail string
	}{
		"default":      {nil, "default", ""},
		"no default":   {map[string]string{"QUEUE_QUEUES": "slow=1,emails=2"}, "emails", ""},
		"MAIL_QUEUE":   {map[string]string{"QUEUE_QUEUES": "default=1,slow=1", "MAIL_QUEUE": "slow"}, "slow", ""},
		"unknown name": {map[string]string{"MAIL_QUEUE": "slow"}, "", `queue "slow" is not in queue.Config.Queues`},
	} {
		t.Run(name, func(t *testing.T) {
			o, jobs := queuetest.Isolate(options(tt.env, &provider{}, nil))
			if tt.fail != "" {
				if _, err := origo.New(o); err == nil || !strings.Contains(err.Error(), tt.fail) {
					t.Fatalf("New = %v, want %q", err, tt.fail)
				}
				return
			}
			h := start(t, o)
			h.must(func(ctx context.Context) error {
				return mail.To(customer).Delay(time.Hour).Send(ctx, shipped{"42"})
			})
			d := jobs.Jobs()[0]
			if d.Job != "mail.deliver" || d.Queue != tt.want || time.Until(d.At) < 59*time.Minute {
				t.Errorf("dispatched %q on %q at %v", d.Job, d.Queue, d.At)
			}
		})
	}
}

// Apps bound mail.Deliver to a job of their own before mail had ShouldQueue.
func TestJobOfTheApp(t *testing.T) {
	p := &provider{}
	mine := queue.Job[mail.Queued]("mail.send")
	o, jobs := queuetest.Isolate(options(nil, p, func(a *core.App) {
		a.QUEUE("mail.send", queue.Attempts(5)).Command(mail.Deliver)
	}))
	h := start(t, o)
	h.must(func(ctx context.Context) error {
		q, err := mail.To(customer).Queued(ctx, shipped{"mine"})
		return errors.Join(err, mine.Dispatch(ctx, q), queueShipped(ctx, "built in"))
	})
	queuetest.AssertDispatched(t, jobs, mine)
	queuetest.AssertCount(t, jobs, 2)
	for _, r := range jobs.Drain(t) {
		if r.Outcome != queue.Succeeded {
			t.Errorf("%s: %s, %v", r.Job, r.Outcome, r.Err)
		}
	}
	if !slices.Equal(p.sent, []string{"mine", "built in"}) {
		t.Errorf("sent %q", p.sent)
	}
}

// The fake of mailtest takes the message before the queue, which has no database here.
func TestIsolatedMailIsNotDispatched(t *testing.T) {
	o, sent := mailtest.Isolate(options(nil, &provider{}, nil))
	h := start(t, o)
	h.must(func(ctx context.Context) error { return queueShipped(ctx, "42") })
	mailtest.AssertQueued(t, sent, func(m shipped, msg mail.Message) bool { return m.Order == "42" && msg.HasTo(customer.Email) })
}
