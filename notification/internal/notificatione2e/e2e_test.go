package notificatione2e_test

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/core"
	db "github.com/go-origo/origo/database"
	"github.com/go-origo/origo/database/dbtest"
	"github.com/go-origo/origo/database/migrate"
	"github.com/go-origo/origo/database/model"
	"github.com/go-origo/origo/database/postgres"
	"github.com/go-origo/origo/database/sqlite"
	"github.com/go-origo/origo/internal/job"
	"github.com/go-origo/origo/mail"
	"github.com/go-origo/origo/mail/mailtest"
	"github.com/go-origo/origo/notification"
	"github.com/go-origo/origo/notification/broadcast"
	"github.com/go-origo/origo/notification/inbox"
	"github.com/go-origo/origo/notification/slack"
	"github.com/go-origo/origo/notification/webhook"
	"github.com/go-origo/origo/queue"
	"github.com/go-origo/origo/queue/queuetest"
	"github.com/go-origo/origo/sms"
	"github.com/go-origo/origo/sms/smstest"
	origotest "github.com/go-origo/origo/testing"
)

type user struct {
	ID    int
	Hook  string
	Phone string
}

func (u *user) NotificationKey() string   { return notification.Key("user", u.ID) }
func (u *user) MailAddress() mail.Address { return mail.Addr(fmt.Sprintf("u%d@example.com", u.ID)) }
func (u *user) WebhookRoute() string      { return u.Hook }

var (
	ana = &user{ID: 1}
	bob = &user{ID: 2}
	// texts sends the texts of origo/sms, as the documentation of NewChannel shows.
	texts = notification.NewChannel("sms",
		func(u *user) string { return u.Phone },
		func(ctx context.Context, to string, text sms.Text) error { return sms.To(to).SendNow(ctx, text) })
)

// stored is a notification for the inbox alone.
type stored struct{ Amount int }

func (n stored) Messages(context.Context, notification.Notifiable) (notification.Messages, error) {
	return notification.Messages{Channels: []any{inbox.Message{Type: "invoice.paid", Data: map[string]int{"amount": n.Amount}}}}, nil
}

// paid is a queued one for many channels.
type paid struct{ Data any }

const signed = `{ "invoice_id": 1, "amount": 4.20 }`

func (paid) ShouldQueue() bool { return true }

func (n paid) Messages(context.Context, *user) (notification.Messages, error) {
	return notification.Messages{
		Mail: mail.Message{Subject: "Paid", Text: "Thanks"},
		Channels: []any{
			inbox.Message{Type: "invoice.paid", Data: n.Data},
			broadcast.Message{Type: "invoice.paid", Data: n.Data},
			webhook.Message{Payload: jsontext.Value(signed), Headers: map[string]string{"X-Signature": "s"}},
			sms.Text("Paid"),
		},
	}, nil
}

// incident goes to addresses without a user.
type incident struct{}

func (incident) ShouldQueue() bool { return true }

func (incident) Messages(context.Context, notification.Recipient) (notification.Messages, error) {
	return notification.Messages{Channels: []any{slack.Message{Text: "Down"}.Header("Down").Divider()}}, nil
}

func onEach(t *testing.T, f func(t *testing.T, url string)) {
	urls := map[string]string{"memory": sqlite.Memory, "sqlite": "sqlite://" + t.TempDir() + "/app.db"}
	if dsn := os.Getenv("ORIGO_TEST_POSTGRES_DSN"); dsn != "" {
		urls["postgres"] = dsn
	}
	for name, url := range urls {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f(t, url)
		})
	}
}

func options(url string, env map[string]string) origo.Options[core.App] {
	vars := map[string]string{
		"DATABASE_URL": url, "DATABASE_CONNECTIONS": "other", "DATABASE_OTHER_URL": url,
		"MAIL_FROM_ADDRESS": "app@example.com", "SMS_FROM": "+15555550100",
		"NOTIFICATION_ALLOW_PRIVATE": "true", "QUEUE_POLL_INTERVAL": "100ms",
	}
	for k, v := range env {
		vars[k] = v
	}
	return origo.Options[core.App]{
		Env: origo.NewEnv(vars),
		Configure: func(cfg *origo.Config, _ *origo.Env) {
			c := origo.Section[db.Config](cfg)
			c.Drivers = []db.Driver{sqlite.Driver, postgres.Driver}
			c.Models = []db.Model{model.Of[inbox.Record]()}
			origo.Section[notification.Config](cfg).Channels = []notification.Channel{
				inbox.Channel, slack.Channel, webhook.Channel, broadcast.Channel, texts,
			}
		},
	}
}

func up(ctx context.Context) error {
	_, err := migrate.Up(ctx, migrate.Options{Migrations: []migrate.Migration{
		{Name: "2026_01_01_000000_create_notifications_table", Run: inbox.CreateTable},
		{Name: "2026_01_02_000000_create_queue", Run: queue.Migrate, NoTransaction: true},
	}})
	return err
}

// start returns an app with its tables, and a function that runs f in one of its commands.
func start(t *testing.T, o origo.Options[core.App]) (*core.App, func(func(context.Context) error)) {
	t.Helper()
	o, d := dbtest.Isolate(t, o)
	app, err := origo.New(o)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = app.Close(context.Background()) })
	run := func(f func(context.Context) error) {
		t.Helper()
		if err := d.Run(f); err != nil {
			t.Fatal(err)
		}
	}
	run(up)
	return app, run
}

func amounts(rs []inbox.Record) (out []string) {
	for _, r := range rs {
		out = append(out, strings.ReplaceAll(string(r.Data), " ", ""))
	}
	return out
}

// count returns how many rows of a table there are.
func count(ctx context.Context, from string) (int, error) {
	var row struct{ N int }
	err := db.SelectOne(ctx, &row, "SELECT count(*) AS n FROM "+from)
	return row.N, err
}

var errRollback = errors.New("roll back")

// rolledBack runs f in a transaction that does not commit.
func rolledBack(ctx context.Context, f func(context.Context) error) error {
	err := db.Transaction(ctx, func(tx context.Context) error {
		if err := f(tx); err != nil {
			return err
		}
		return errRollback
	})
	if errors.Is(err, errRollback) {
		return nil
	}
	return err
}

func TestInbox(t *testing.T) {
	onEach(t, func(t *testing.T, url string) {
		now := time.Date(2030, 1, 1, 12, 0, 0, 0, time.UTC)
		clock := origotest.FreezeTime(now)
		o := options(url, nil)
		o.Config.Clock = clock.Now
		_, run := start(t, o)
		mine := inbox.For(ana)
		run(func(ctx context.Context) error {
			for i := range 3 {
				if err := notification.Send[notification.Notifiable](ctx, stored{i}, ana, bob); err != nil {
					return err
				}
				clock.Travel(time.Hour)
			}
			// Also on a ctx of another connection, whose schema has no table.
			return notification.Send[notification.Notifiable](db.Connection(ctx, "other"), stored{9}, &user{ID: 3})
		})
		var ids []string
		run(func(ctx context.Context) error {
			page, err := mine.List(ctx, db.Cursor("", 2))
			if err != nil {
				return err
			}
			if got := amounts(page.Data); !page.HasMore || !slices.Equal(got, []string{`{"amount":2}`, `{"amount":1}`}) {
				t.Errorf("first page = %v", got)
			}
			first := page.Data[1]
			if first.Type != "invoice.paid" || first.ReadAt != nil || !first.CreatedAt.Equal(now.Add(time.Hour)) || first.NotifiableType != "user" || first.NotifiableID != "1" {
				t.Errorf("record = %+v", first)
			}
			ids = append(ids, page.Data[0].ID, page.Data[1].ID)
			page, err = mine.List(ctx, db.Cursor(page.NextCursor, 2))
			if got := amounts(page.Data); page.HasMore || !slices.Equal(got, []string{`{"amount":0}`}) {
				t.Errorf("second page = %v", got)
			}
			return err
		})
		run(func(ctx context.Context) error {
			// Another user's ID is as unknown as a wrong one.
			for _, id := range []string{ids[0], "nope", ""} {
				in := inbox.For(bob)
				_, err := in.Find(ctx, id)
				for _, err := range []error{err, in.MarkAsRead(ctx, id), in.Delete(ctx, id)} {
					if !errors.Is(err, inbox.NotFound{}) {
						t.Errorf("%q: %v", id, err)
					}
				}
			}
			if err := mine.MarkAsRead(ctx, ids[0]); err != nil {
				return err
			}
			read := clock.Now()
			clock.Travel(time.Minute)
			if err := mine.MarkAsRead(ctx, ids[0]); err != nil { // keeps the first time
				return err
			}
			r, err := mine.Find(ctx, ids[0])
			if err != nil || r.ReadAt == nil || !r.ReadAt.Equal(read) {
				t.Errorf("read = %+v, %v", r, err)
			}
			if n, err := mine.UnreadCount(ctx); n != 2 || err != nil {
				t.Errorf("UnreadCount = %d, %v", n, err)
			}
			if page, err := mine.Unread().List(ctx, db.Cursor("", 10)); len(page.Data) != 2 || err != nil {
				t.Errorf("Unread = %+v, %v", page, err)
			}
			if n, err := mine.MarkAllAsRead(ctx); n != 2 || err != nil {
				t.Errorf("MarkAllAsRead = %d, %v", n, err)
			}
			if n, err := inbox.For(bob).UnreadCount(ctx); n != 3 || err != nil {
				t.Errorf("bob's UnreadCount = %d, %v", n, err)
			}
			if err := mine.Delete(ctx, ids[0]); err != nil {
				return err
			}
			if n, err := mine.Count(ctx); n != 2 || err != nil {
				t.Errorf("Count = %d, %v", n, err)
			}
			return nil
		})
		run(func(ctx context.Context) error {
			// It is 15:01: the first one of each is from 12:00.
			if n, err := inbox.Prune(ctx, 3*time.Hour); n != 2 || err != nil {
				t.Errorf("Prune = %d, %v", n, err)
			}
			if _, err := inbox.Prune(ctx, 0); err == nil {
				t.Error("Prune(0) would delete everything")
			}
			for _, u := range []notification.Notifiable{nil, (*user)(nil), noKey{}} {
				if _, err := inbox.For(u).Count(ctx); err == nil {
					t.Errorf("%#v has an inbox", u)
				}
			}
			return nil
		})
		run(func(ctx context.Context) error {
			seventh := &user{ID: 7}
			if err := rolledBack(ctx, func(tx context.Context) error {
				return notification.Send[notification.Notifiable](tx, stored{}, seventh)
			}); err != nil {
				return err
			}
			if n, err := inbox.For(seventh).Count(ctx); n != 0 || err != nil {
				t.Errorf("after a rollback Count = %d, %v", n, err)
			}
			return inbox.DropTable(ctx)
		})
	})
}

type noKey struct{}

func (noKey) NotificationKey() string { return "" }

type request struct{ key, signature, body string }

// receiver answers each request with the next status.
func receiver(t *testing.T, statuses ...int) (url string, requests func() []request) {
	var mu sync.Mutex
	var all []request
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		defer mu.Unlock()
		all = append(all, request{r.Header.Get("Idempotency-Key"), r.Header.Get("X-Signature"), string(body)})
		status := statuses[min(len(all), len(statuses))-1]
		if status == http.StatusTooManyRequests {
			w.Header().Set("Retry-After", "1")
		}
		w.WriteHeader(status)
	}))
	t.Cleanup(srv.Close)
	return srv.URL + "/token", func() []request { mu.Lock(); defer mu.Unlock(); return slices.Clone(all) }
}

// A notification with ShouldQueue needs nothing but the queue channel, and each of its
// messages is retried on its own.
func TestWorkers(t *testing.T) {
	onEach(t, func(t *testing.T, url string) {
		flaky, flakyRequests := receiver(t, 429, 500, 200)
		gone, goneRequests := receiver(t, 404)
		team, teamRequests := receiver(t, 200)
		var mu sync.Mutex
		outcomes := map[string]int{}
		var live []broadcast.Payload
		o := options(url, map[string]string{"NOTIFICATION_SLACK_URL": team, "NOTIFICATION_QUEUE": "slow", "QUEUE_QUEUES": "default=2,slow=5"})
		o.Config.Channels = []core.Channel{queue.New()}
		o.Routes = func(a *core.App) {
			a.On(queue.Processed).Command(func(_ context.Context, r queue.Result) (core.NoOutput, core.NoErrors) {
				mu.Lock()
				defer mu.Unlock()
				outcomes[string(r.Outcome)]++
				if r.Attempt.Job != "notification.deliver" || r.Attempt.Queue != "slow" {
					t.Errorf("job = %+v", r)
				}
				return core.NoOutput{}, nil
			})
			a.On(broadcast.Event).Command(func(_ context.Context, p broadcast.Payload) (core.NoOutput, core.NoErrors) {
				mu.Lock()
				defer mu.Unlock()
				live = append(live, p)
				return core.NoOutput{}, nil
			})
		}
		o, sent := mailtest.Isolate(o)
		o, phone := smstest.Isolate(o)
		app, run := start(t, o)

		const large = 1<<62 + 1 // more than a float64 holds
		run(func(ctx context.Context) error {
			if err := rolledBack(ctx, func(tx context.Context) error {
				return notification.Send(tx, paid{1}, bob)
			}); err != nil {
				return err
			}
			return db.Transaction(ctx, func(tx context.Context) error {
				if err := notification.Send(tx, paid{map[string]int{"n": large}}, &user{ID: 1, Hook: flaky, Phone: "+15555550123"}); err != nil {
					return err
				}
				if err := notification.Send(tx, paid{2}, &user{ID: 4, Hook: gone}); err != nil {
					return err
				}
				return notification.Send(tx, incident{}, notification.Route("slack", notification.DefaultRoute))
			})
		})
		run(func(ctx context.Context) error {
			if n, err := inbox.For(ana).Count(ctx); n != 0 || err != nil {
				t.Errorf("stored %d before a worker runs, %v", n, err)
			}
			n, err := count(ctx, "river_job WHERE CAST(args AS text) LIKE '%"+team+"%'")
			if err != nil || n != 0 {
				t.Errorf("the queue stores the configured URL: %d, %v", n, err)
			}
			return nil
		})
		mailtest.AssertNothingSent(t, sent)

		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() { done <- app.Exec(ctx) }()
		ended := func(outcome string) int { mu.Lock(); defer mu.Unlock(); return outcomes[outcome] }
		// 5 for ana, 3 for the other, and the Slack of the team.
		for end := time.Now().Add(60 * time.Second); (ended("succeeded") < 9 || ended("failed") < 1) && time.Now().Before(end); {
			time.Sleep(20 * time.Millisecond)
		}
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
		// The flaky webhook is snoozed, retried and delivered without repeating the others; the
		// one that refuses the message is given up at once.
		if ended("succeeded") != 9 || ended("snoozed") != 1 || ended("retrying") != 1 || ended("failed") != 1 {
			t.Errorf("outcomes = %v", outcomes)
		}
		r := flakyRequests()
		if len(r) != 3 || r[0].key == "" || r[0] != r[2] || r[0].signature != "s" || r[0].body != signed {
			t.Errorf("requests = %q", r)
		}
		if r := goneRequests(); len(r) != 1 {
			t.Errorf("%d requests to the webhook that is gone", len(r))
		}
		if r := teamRequests(); len(r) != 1 || !strings.Contains(r[0].body, `"type":"divider"`) {
			t.Errorf("slack = %q", r)
		}
		mailtest.AssertSentCount(t, sent, 2)
		smstest.AssertSentCount(t, phone, 1)
		smstest.AssertSent(t, phone, "+15555550123")
		run(func(ctx context.Context) error {
			page, err := inbox.For(ana).List(ctx, db.Cursor("", 5))
			if got := amounts(page.Data); err != nil || len(got) != 1 || got[0] != fmt.Sprintf(`{"n":%d}`, large) {
				t.Fatalf("stored %v, %v", got, err)
			}
			id := page.Data[0].ID
			if !slices.ContainsFunc(live, func(p broadcast.Payload) bool {
				return p.ID == id && p.CreatedAt.Truncate(time.Microsecond).Equal(page.Data[0].CreatedAt.Truncate(time.Microsecond))
			}) || id != r[0].key {
				t.Errorf("no broadcast of %+v: %+v", page.Data[0], live)
			}
			if m := sent.Messages(); !slices.ContainsFunc(m, func(m mailtest.Recorded) bool { return m.Message.ID == id }) {
				t.Errorf("no email has the ID %s", id)
			}
			if n, err := inbox.For(bob).Count(ctx); n != 0 || err != nil {
				t.Errorf("after a rollback %d stored, %v", n, err)
			}
			return nil
		})
	})
}

// A command outside a transaction queues all of the messages or none.
func TestQueuedAllOrNone(t *testing.T) {
	dsn := os.Getenv("ORIGO_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("ORIGO_TEST_POSTGRES_DSN is not set")
	}
	o := options(dsn, nil)
	o.Config.Channels = []core.Channel{queue.New()}
	_, run := start(t, o)
	run(func(ctx context.Context) error {
		// JSONB does not store a NUL, which only the second job has.
		if err := notification.Send(ctx, paid{"\x00"}, ana); err == nil {
			t.Error("Send succeeded")
		}
		n, err := count(ctx, "river_job")
		if n != 0 {
			t.Errorf("%d jobs", n)
		}
		return err
	})
}

// A job that runs twice stores one notification, and does not mark it as unread.
func TestDeliverTwice(t *testing.T) {
	onEach(t, func(t *testing.T, url string) {
		o := options(url, nil)
		o.Config.Channels = []core.Channel{queue.New()}
		o, jobs := queuetest.Isolate(o)
		o, _ = mailtest.Isolate(o)
		_, run := start(t, o)
		run(func(ctx context.Context) error { return notification.Send(ctx, paid{1}, ana) })
		queuetest.AssertCount(t, jobs, 3) // without the channels where ana has no address
		first := jobs.Jobs()
		drain := func() {
			for _, r := range jobs.Drain(t) {
				if r.Outcome != queue.Succeeded {
					t.Errorf("%+v", r)
				}
			}
		}
		drain()
		run(func(ctx context.Context) error {
			if _, err := inbox.For(ana).MarkAllAsRead(ctx); err != nil {
				return err
			}
			for _, d := range first {
				if err := job.Dispatch(ctx, d.Job, d.Input, 0); err != nil {
					return err
				}
			}
			return nil
		})
		drain()
		run(func(ctx context.Context) error {
			n, err := inbox.For(ana).Count(ctx)
			unread, _ := inbox.For(ana).UnreadCount(ctx)
			if n != 1 || unread != 0 {
				t.Errorf("%d stored, %d unread", n, unread)
			}
			return err
		})
	})
}

// Without the queue channel, a notification with ShouldQueue leaves after the commit.
func TestShouldQueueWithoutAQueue(t *testing.T) {
	onEach(t, func(t *testing.T, url string) {
		o, sent := mailtest.Isolate(options(url, nil))
		_, run := start(t, o)
		run(func(ctx context.Context) error {
			if err := rolledBack(ctx, func(tx context.Context) error { return notification.Send(tx, paid{1}, bob) }); err != nil {
				return err
			}
			return db.Transaction(ctx, func(tx context.Context) error {
				if err := notification.Send(tx, paid{1}, ana); err != nil {
					return err
				}
				mailtest.AssertNothingSent(t, sent)
				return nil
			})
		})
		mailtest.AssertSentCount(t, sent, 1)
		run(func(ctx context.Context) error {
			if n, err := inbox.For(ana).Count(ctx); n != 1 || err != nil {
				t.Errorf("%d stored, %v", n, err)
			}
			return rolledBack(ctx, func(tx context.Context) error { return notification.SendNow(tx, paid{1}, bob) })
		})
		mailtest.AssertSentTo(t, sent, "u2@example.com") // SendNow does not wait for the commit
	})
}
