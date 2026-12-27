package notificationse2e_test

import (
	"context"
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
	"github.com/go-origo/origo/mail"
	"github.com/go-origo/origo/mail/mailtest"
	"github.com/go-origo/origo/notifications"
	"github.com/go-origo/origo/notifications/notificationtest"
	"github.com/go-origo/origo/queue"
	"github.com/go-origo/origo/queue/queuetest"
	origotest "github.com/go-origo/origo/testing"
)

type user struct{ ID int }

func (u user) NotificationKey() string   { return notifications.Key("user", u.ID) }
func (u user) MailAddress() mail.Address { return mail.Addr(fmt.Sprintf("u%d@example.com", u.ID)) }

type paid struct{ Amount int }

func (paid) Type() string                      { return "invoice.paid" }
func (paid) Via(context.Context, any) []string { return []string{notifications.ChannelDatabase} }
func (p paid) ToDatabase(context.Context, any) (any, error) {
	return map[string]int{"amount": p.Amount}, nil
}
func (paid) ToMail(context.Context, any) (mail.Mailable, error) {
	return mail.Message{Subject: "Paid", Text: "Thanks"}, nil
}
func (p paid) ToWebhook(context.Context, any) (notifications.WebhookMessage, error) {
	return notifications.WebhookMessage{Payload: p}, nil
}

var (
	ana    = user{1}
	bob    = user{2}
	notify = queue.Job[notifications.Queued]("notifications.send")
)

func targets(t *testing.T) map[string]string {
	urls := map[string]string{"memory": sqlite.Memory, "sqlite": "sqlite://" + t.TempDir() + "/app.db"}
	if dsn := os.Getenv("ORIGO_TEST_POSTGRES_DSN"); dsn != "" {
		urls["postgres"] = dsn
	}
	return urls
}

func options(url string) origo.Options[core.App] {
	return origo.Options[core.App]{
		Env: origo.NewEnv(map[string]string{
			"DATABASE_URL": url, "DATABASE_CONNECTIONS": "other", "DATABASE_OTHER_URL": url,
			"MAIL_FROM_ADDRESS": "app@example.com", "NOTIFICATIONS_ALLOW_INSECURE_URLS": "true",
			"QUEUE_POLL_INTERVAL": "100ms",
		}),
		Configure: func(cfg *origo.Config, _ *origo.Env) {
			c := origo.Section[db.Config](cfg)
			c.Drivers = []db.Driver{sqlite.Driver, postgres.Driver}
			c.Models = []db.Model{model.Of[notifications.Record]()}
		},
	}
}

func up(ctx context.Context, more ...migrate.Migration) error {
	_, err := migrate.Up(ctx, migrate.Options{Migrations: append([]migrate.Migration{
		{Name: "2026_01_01_000000_create_notifications_table", Run: notifications.CreateNotificationsTable},
	}, more...)})
	return err
}

func start(t *testing.T, o origo.Options[core.App]) (*core.App, func(func(context.Context) error)) {
	t.Helper()
	o, d := dbtest.Isolate(t, o)
	app, err := origo.New(o)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = app.Close(context.Background()) })
	return app, func(f func(context.Context) error) {
		t.Helper()
		if err := d.Run(f); err != nil {
			t.Fatal(err)
		}
	}
}

func amounts(rs []notifications.Record) (out []string) {
	for _, r := range rs {
		out = append(out, strings.ReplaceAll(string(r.Data), " ", ""))
	}
	return out
}

func TestDatabase(t *testing.T) {
	for name, url := range targets(t) {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			now := time.Date(2030, 1, 1, 12, 0, 0, 0, time.UTC)
			clock := origotest.FreezeTime(now)
			o := options(url)
			o.Config.Clock = clock.Now
			_, run := start(t, o)
			inbox := notifications.For(ana)
			run(func(ctx context.Context) error { return up(ctx) })
			run(func(ctx context.Context) error {
				for i := range 3 {
					if err := notifications.SendMany(ctx, []user{ana, bob}, paid{i}); err != nil {
						return err
					}
					clock.Travel(time.Hour)
				}
				// A route by key, also on a ctx of another connection, whose schema has no table.
				return notifications.Route("database", "team:1").Send(db.Connection(ctx, "other"), paid{9})
			})
			var ids []string
			run(func(ctx context.Context) error {
				page, err := inbox.List(ctx, db.Cursor("", 2))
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
				page, err = inbox.List(ctx, db.Cursor(page.NextCursor, 2))
				if got := amounts(page.Data); page.HasMore || !slices.Equal(got, []string{`{"amount":0}`}) {
					t.Errorf("second page = %v", got)
				}
				return err
			})
			run(func(ctx context.Context) error {
				// Another recipient's ID is as unknown as a wrong one.
				for _, id := range []string{ids[0], "nope", ""} {
					in := notifications.For(bob)
					_, err := in.Find(ctx, id)
					for _, err := range []error{err, in.MarkAsRead(ctx, id), in.Delete(ctx, id)} {
						if !errors.Is(err, notifications.NotificationNotFound{}) {
							t.Errorf("%q: %v", id, err)
						}
					}
				}
				if err := inbox.MarkAsRead(ctx, ids[0]); err != nil {
					return err
				}
				read := clock.Now()
				clock.Travel(time.Minute)
				if err := inbox.MarkAsRead(ctx, ids[0]); err != nil { // keeps the first time
					return err
				}
				r, err := inbox.Find(ctx, ids[0])
				if err != nil || r.ReadAt == nil || !r.ReadAt.Equal(read) {
					t.Errorf("read = %+v, %v", r, err)
				}
				if n, err := inbox.UnreadCount(ctx); n != 2 || err != nil {
					t.Errorf("UnreadCount = %d, %v", n, err)
				}
				if page, err := inbox.Unread().List(ctx, db.Cursor("", 10)); len(page.Data) != 2 || err != nil {
					t.Errorf("Unread = %+v, %v", page, err)
				}
				if n, err := inbox.MarkAllAsRead(ctx); n != 2 || err != nil {
					t.Errorf("MarkAllAsRead = %d, %v", n, err)
				}
				if n, err := notifications.For(bob).UnreadCount(ctx); n != 3 || err != nil {
					t.Errorf("bob's UnreadCount = %d, %v", n, err)
				}
				if err := inbox.Delete(ctx, ids[0]); err != nil {
					return err
				}
				if n, err := inbox.Count(ctx); n != 2 || err != nil {
					t.Errorf("Count = %d, %v", n, err)
				}
				return nil
			})
			run(func(ctx context.Context) error {
				// It is 15:01: the first one of each is from 12:00.
				if n, err := notifications.Prune(ctx, 3*time.Hour); n != 2 || err != nil {
					t.Errorf("Prune = %d, %v", n, err)
				}
				if _, err := notifications.Prune(ctx, 0); err == nil {
					t.Error("Prune(0) would delete everything")
				}
				if _, err := notifications.For("ana").Count(ctx); !errors.Is(err, notifications.ErrNoRoute) {
					t.Errorf("no key = %v", err)
				}
				return nil
			})
			errRollback := errors.New("roll back")
			run(func(ctx context.Context) error {
				err := db.Transaction(ctx, func(tx context.Context) error {
					if err := notifications.Send(tx, user{7}, paid{}); err != nil {
						return err
					}
					return errRollback
				})
				if !errors.Is(err, errRollback) {
					return err
				}
				if n, err := notifications.For(user{7}).Count(ctx); n != 0 || err != nil {
					t.Errorf("after a rollback Count = %d, %v", n, err)
				}
				return notifications.DropNotificationsTable(ctx)
			})
		})
	}
}

// A job that runs twice stores one notification, and does not mark it as unread.
func TestDeliverTwice(t *testing.T) {
	for name, url := range targets(t) {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, run := start(t, options(url))
			run(func(ctx context.Context) error { return up(ctx) })
			run(func(ctx context.Context) error {
				jobs, err := notifications.To(ana).Queued(ctx, paid{1})
				if err != nil {
					return err
				}
				for range 2 {
					if _, err := notifications.Deliver(ctx, jobs[0]); err != nil {
						return err
					}
					if err := notifications.For(ana).MarkAsRead(ctx, jobs[0].ID); err != nil {
						return err
					}
					if n, err := notifications.For(ana).UnreadCount(ctx); n != 0 || err != nil {
						t.Errorf("UnreadCount = %d, %v", n, err)
					}
				}
				if _, err := notifications.Deliver(ctx, jobs[0]); err != nil {
					return err
				}
				r, err := notifications.For(ana).Find(ctx, jobs[0].ID)
				if n, _ := notifications.For(ana).Count(ctx); n != 1 || r.ReadAt == nil {
					t.Errorf("%d stored, %+v", n, r)
				}
				return err
			})
		})
	}
}

// webhook answers each request with the next status.
func webhook(t *testing.T, statuses ...int) (url string, keys func() []string) {
	var mu sync.Mutex
	var all []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		mu.Lock()
		defer mu.Unlock()
		all = append(all, r.Header.Get("Idempotency-Key"))
		status := statuses[min(len(all), len(statuses))-1]
		if status == http.StatusTooManyRequests {
			w.Header().Set("Retry-After", "1")
		}
		w.WriteHeader(status)
	}))
	t.Cleanup(srv.Close)
	return srv.URL, func() []string { mu.Lock(); defer mu.Unlock(); return slices.Clone(all) }
}

func TestQueue(t *testing.T) {
	dsn := os.Getenv("ORIGO_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("ORIGO_TEST_POSTGRES_DSN is not set")
	}
	flaky, flakyKeys := webhook(t, 429, 500, 200)
	gone, goneKeys := webhook(t, 404)
	var mu sync.Mutex
	var outcomes []string
	o := options(dsn)
	o.Config.Channels = []core.Channel{queue.New()}
	o.Routes = func(a *core.App) {
		a.Queue("notifications.send", queue.Backoff(100*time.Millisecond), queue.Attempts(2)).Command(notifications.Deliver)
		a.On(queue.Processed).Command(func(_ context.Context, r queue.Result) (core.NoOutput, core.NoErrors) {
			mu.Lock()
			defer mu.Unlock()
			outcomes = append(outcomes, string(r.Outcome))
			return core.NoOutput{}, nil
		})
	}
	o, sent := mailtest.Isolate(o)
	app, run := start(t, o)
	run(func(ctx context.Context) error {
		return up(ctx, migrate.Migration{Name: "2026_01_02_000000_create_queue", Run: queue.Migrate, NoTransaction: true})
	})

	errRollback := errors.New("roll back")
	dispatch := func(ctx context.Context, p notifications.Pending, n notifications.Notification) error {
		jobs, err := p.Queued(ctx, n)
		if err != nil {
			return err
		}
		return notify.DispatchMany(ctx, jobs)
	}
	run(func(ctx context.Context) error {
		err := db.Transaction(ctx, func(tx context.Context) error {
			if err := dispatch(tx, notifications.To(bob).Via("mail", "database"), paid{1}); err != nil {
				return err
			}
			return errRollback
		})
		if !errors.Is(err, errRollback) {
			return err
		}
		return db.Transaction(ctx, func(tx context.Context) error {
			if err := dispatch(tx, notifications.To(ana).Via("mail", "database"), paid{2}); err != nil {
				return err
			}
			return dispatch(tx, notifications.To(notifications.Route("webhook", flaky), notifications.Route("webhook", gone)), paid{3})
		})
	})
	mailtest.AssertNothingSent(t, sent)

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- app.Exec(ctx) }()
	count := func(outcome string) (n int) {
		mu.Lock()
		defer mu.Unlock()
		for _, x := range outcomes {
			if x == outcome {
				n++
			}
		}
		return n
	}
	deadline := time.Now().Add(30 * time.Second)
	for (count("succeeded") < 3 || count("failed") < 1) && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	cancel()
	if err := <-done; err != nil {
		t.Error(err)
	}
	// The flaky webhook is snoozed, retried and delivered without repeating the others; the
	// one that refuses the message is given up at once.
	if count("succeeded") != 3 || count("snoozed") != 1 || count("retrying") != 1 || count("failed") != 1 {
		t.Errorf("outcomes = %v", outcomes)
	}
	if k := flakyKeys(); len(k) != 3 || k[0] == "" || k[0] != k[2] {
		t.Errorf("Idempotency-Key = %q", k)
	}
	if k := goneKeys(); len(k) != 1 {
		t.Errorf("%d requests to the webhook that is gone", len(k))
	}
	mailtest.AssertSentCount(t, sent, 1)
	mailtest.AssertSentTo(t, sent, "u1@example.com")
	run(func(ctx context.Context) error {
		n, err := notifications.For(ana).Count(ctx)
		m, _ := notifications.For(bob).Count(ctx)
		if n != 1 || m != 0 {
			t.Errorf("stored %d and %d", n, m)
		}
		return err
	})
}

// The fakes of the queue and of notifications work together, without a database.
func TestFakes(t *testing.T) {
	var cmd *core.Command[core.NoInput, core.NoOutput]
	o := origo.Options[core.App]{
		Env:    origo.NewEnv(map[string]string{"MAIL_FROM_ADDRESS": "app@example.com"}),
		Config: origo.Config{Channels: []core.Channel{queue.New()}},
		Routes: func(a *core.App) {
			a.Queue("notifications.send").Command(notifications.Deliver)
			cmd = a.Command(func(ctx context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
				jobs, err := notifications.To(ana).Via("mail", "database").Queued(ctx, paid{5})
				if err != nil {
					return core.NoOutput{}, err
				}
				err = notify.DispatchMany(ctx, jobs)
				return core.NoOutput{}, err
			})
		},
	}
	o, jobs := queuetest.Isolate(o)
	o, sent := notificationtest.Isolate(o)
	app, err := origo.New(o)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = app.Close(context.Background()) }()
	if _, err := cmd.Call(t.Context(), core.NoInput{}); err != nil {
		t.Fatal(err)
	}
	queuetest.AssertCount(t, jobs, 2)
	notificationtest.AssertNothingSent(t, sent)
	for _, r := range jobs.Drain(t) {
		if r.Outcome != queue.Succeeded {
			t.Errorf("%+v", r)
		}
	}
	notificationtest.AssertCount(t, sent, 2)
	notificationtest.AssertSentTo(t, sent, ana, func(p paid) bool { return p.Amount == 5 })
}
