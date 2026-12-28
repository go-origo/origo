package webhooke2e

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/cli"
	"github.com/go-origo/origo/core"
	db "github.com/go-origo/origo/database"
	"github.com/go-origo/origo/database/dbtest"
	"github.com/go-origo/origo/database/migrate"
	"github.com/go-origo/origo/database/postgres"
	"github.com/go-origo/origo/database/sqlite"
	"github.com/go-origo/origo/queue"
	"github.com/go-origo/origo/queue/queuetest"
	origotest "github.com/go-origo/origo/testing"
	"github.com/go-origo/origo/webhook"
	"github.com/go-origo/origo/webhook/webhooktest"
)

const owner = "team:1"

// databaseURL is where the tests run.
var databaseURL = sqlite.Memory

// TestMain runs the tests on SQLite, then on PostgreSQL if there is a server for them.
func TestMain(m *testing.M) {
	code := m.Run()
	if dsn := os.Getenv("ORIGO_TEST_POSTGRES_DSN"); dsn != "" {
		fmt.Println("=== the same on PostgreSQL")
		databaseURL = dsn
		code = max(code, m.Run())
	}
	os.Exit(code)
}

type paid struct {
	OrderID int           `json:"order_id"`
	Took    time.Duration `json:"took"`
}

var paidHook = webhook.Event[paid]("order.paid")

type env struct {
	*origotest.Client
	t        *testing.T
	d        *dbtest.DB
	clock    *origotest.Clock
	jobs     *queuetest.Fake
	disabled []webhook.Disabled
}

func options(vars map[string]string) origo.Options[core.App] {
	all := map[string]string{
		"DATABASE_URL": databaseURL, "HASH_KEY": base64.StdEncoding.EncodeToString([]byte("0123456789abcdef0123456789abcdef")),
		"WEBHOOK_ALLOW_PRIVATE": "true",
	}
	for k, v := range vars {
		all[k] = v
	}
	return origo.Options[core.App]{
		Env:    origo.NewEnv(all),
		Config: origo.Config{CLI: &cli.Config{}, Channels: []core.Channel{queue.New()}},
		Configure: func(cfg *origo.Config, _ *origo.Env) {
			origo.Section[db.Config](cfg).Drivers = []db.Driver{sqlite.Driver, postgres.Driver}
		},
	}
}

func start(t *testing.T, vars map[string]string) *env {
	t.Helper()
	e := &env{t: t, clock: origotest.FreezeTime(time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC))}
	o := options(vars)
	o.Routes = func(a *core.App) {
		a.On(webhook.EndpointDisabled).Command(func(_ context.Context, in webhook.Disabled) (core.NoOutput, core.NoErrors) {
			e.disabled = append(e.disabled, in)
			return core.NoOutput{}, nil
		})
	}
	o, e.d = dbtest.Isolate(t, o)
	o, e.jobs = queuetest.Isolate(o)
	e.Client = origotest.New(t, o, origotest.WithClock(e.clock))
	e.must(func(ctx context.Context) error {
		_, err := migrate.Up(ctx, migrate.Options{Migrations: []migrate.Migration{{Name: "2026_01_01_000000_create_webhook_tables", Run: webhook.CreateTables}}})
		return err
	})
	return e
}

func (e *env) do(f func(context.Context) error) error { e.t.Helper(); return e.d.Setup(f) }

func (e *env) must(f func(context.Context) error) {
	e.t.Helper()
	if err := e.do(f); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) endpoint(owner, url string, events ...string) (ep webhook.Endpoint, secret string) {
	e.t.Helper()
	if len(events) == 0 {
		events = []string{"order.paid"}
	}
	e.must(func(ctx context.Context) (err error) {
		ep, secret, err = webhook.CreateEndpoint(ctx, owner, webhook.NewEndpoint{URL: url, Events: events})
		return err
	})
	return ep, secret
}

func (e *env) receiver(statuses ...int) (*webhooktest.Receiver, webhook.Endpoint) {
	e.t.Helper()
	r := webhooktest.NewReceiver(e.t, statuses...)
	ep, secret := e.endpoint(owner, r.URL)
	r.Secret(secret)
	return r, ep
}

func (e *env) send(id int) {
	e.t.Helper()
	e.must(func(ctx context.Context) error { return paidHook.Send(ctx, owner, paid{OrderID: id}) })
}

func (e *env) log(endpoint string) []webhook.Delivery {
	e.t.Helper()
	var page db.Paginator[webhook.Delivery]
	e.must(func(ctx context.Context) (err error) {
		page, err = webhook.Deliveries(ctx, owner, endpoint, db.Page(1, 50))
		return err
	})
	return page.Data
}

// run does the jobs that wait, moving the clock to the time of each, and returns how long
// each of them waited. It does not do the jobs that they queue.
func (e *env) run() []time.Duration {
	e.t.Helper()
	jobs := e.jobs.Jobs()
	e.jobs.Reset()
	var out []time.Duration
	for _, j := range jobs {
		wait := time.Duration(0)
		if !j.At.IsZero() {
			wait = max(j.At.Sub(e.clock.Now()), 0)
			e.clock.Travel(wait)
		}
		out = append(out, wait)
		if r := queuetest.Attempt(e.t, e.jobs, queue.Job[any](j.Job), j.Input); r.Outcome != queue.Succeeded {
			e.t.Fatalf("%s = %+v", j.Job, r)
		}
	}
	return out
}

func TestSendJoinsTheTransaction(t *testing.T) {
	e := start(t, nil)
	r, ep := e.receiver()
	e.endpoint(owner, r.URL+"/other", "order.refunded")
	e.endpoint("team:2", r.URL+"/foreign")
	boom := errors.New("boom")
	if err := e.do(func(ctx context.Context) error {
		return db.Transaction(ctx, func(ctx context.Context) error {
			if err := paidHook.Send(ctx, owner, paid{OrderID: 1}); err != nil {
				return err
			}
			return boom
		})
	}); !errors.Is(err, boom) {
		t.Fatal(err)
	}
	if n := len(e.jobs.Jobs()); n != 0 || len(e.log(ep.ID)) != 0 {
		t.Fatalf("%d jobs after a rollback", n)
	}
	e.must(func(ctx context.Context) error {
		return db.Transaction(ctx, func(ctx context.Context) error {
			return paidHook.Send(ctx, owner, paid{OrderID: 42, Took: 2 * time.Second})
		})
	})
	if got := e.log(ep.ID); len(got) != 1 || got[0].Status != webhook.Pending || got[0].NextAttemptAt == nil || got[0].AttemptedAt != nil {
		t.Fatalf("before the attempt = %+v", got)
	}
	if n := len(e.run()); n != 1 || len(e.jobs.Jobs()) != 0 {
		t.Fatalf("%d jobs, want the one of the endpoint that matches", n)
	}
	got := r.Received()
	if len(got) != 1 || string(got[0].Body) != `{"type":"order.paid","timestamp":"2030-01-01T00:00:00Z","data":{"order_id":42,"took":"2s"}}` {
		t.Fatalf("received %+v", got)
	}
	if h := got[0].Header; h.Get("Content-Type") != "application/json" || h.Get("User-Agent") != "origo-webhook" {
		t.Errorf("header = %v", h)
	}
	d := e.log(ep.ID)[0]
	if d.MessageID != got[0].ID || d.Type != "order.paid" || d.Status != webhook.Succeeded || d.Attempts != 1 ||
		*d.ResponseStatus != 200 || d.Error != "" || d.Duration <= 0 || d.AttemptedAt == nil || d.NextAttemptAt != nil {
		t.Errorf("delivery = %+v", d)
	}
}

func TestRetriesThenDisables(t *testing.T) {
	e := start(t, nil)
	r, ep := e.receiver(500)
	e.send(1)
	var waited []time.Duration
	total := time.Duration(0)
	for len(e.jobs.Jobs()) > 0 {
		waited = append(waited, e.run()...)
	}
	for i, min := range []time.Duration{
		0, 5 * time.Second, 5 * time.Minute, 30 * time.Minute, 2 * time.Hour, 5 * time.Hour,
		10 * time.Hour, 14 * time.Hour, 20 * time.Hour, 24 * time.Hour,
	} {
		if i >= len(waited) || waited[i] < min || waited[i] > min+min/10 {
			t.Fatalf("waited %v", waited)
		}
		total += waited[i]
	}
	if len(waited) != 10 || total < 75*time.Hour || total > 84*time.Hour {
		t.Errorf("waited %v, %v in all", waited, total)
	}
	got := r.Received()
	for _, m := range got {
		if m.ID != got[0].ID || string(m.Body) != string(got[0].Body) {
			t.Errorf("an attempt sent %+v, the first %+v", m, got[0])
		}
	}
	if d := e.log(ep.ID)[0]; d.Status != webhook.Failed || d.Attempts != 10 || *d.ResponseStatus != 500 || d.NextAttemptAt != nil {
		t.Errorf("delivery = %+v", d)
	}
	if len(e.disabled) != 0 {
		t.Fatalf("disabled after three days: %+v", e.disabled)
	}

	// Another one is given up more than 5 days after the first failure. A third one that
	// still waits then fails without a request.
	e.send(2)
	for len(e.jobs.Jobs()) > 0 {
		if len(r.Received()) == 19 {
			e.send(3)
		}
		e.run()
	}
	want := webhook.Disabled{Owner: owner, Endpoint: ep, Reason: "every delivery has failed for 5 days"}
	if len(e.disabled) != 1 || e.disabled[0].Endpoint.DisabledAt == nil {
		t.Fatalf("disabled = %+v", e.disabled)
	}
	want.Endpoint.DisabledAt = e.disabled[0].Endpoint.DisabledAt
	if got := e.disabled[0]; got.Owner != want.Owner || got.Reason != want.Reason || got.Endpoint.ID != ep.ID || got.Endpoint.URL != r.URL || !slices.Equal(got.Endpoint.Events, ep.Events) {
		t.Errorf("event = %+v, want %+v", got, want)
	}
	if d := e.log(ep.ID)[0]; d.Status != webhook.Failed || d.Attempts != 0 || d.Error != "the endpoint is disabled" {
		t.Errorf("the one that waited = %+v", d)
	}
	n := len(r.Received())
	e.send(4)
	if len(e.jobs.Jobs()) != 0 || len(e.log(ep.ID)) != 3 {
		t.Error("a disabled endpoint gets events")
	}
	id := e.log(ep.ID)[0].ID
	if err := e.do(func(ctx context.Context) error { return webhook.Redeliver(ctx, owner, id) }); !isRefused(err, "disabled") {
		t.Errorf("Redeliver to a disabled endpoint = %v", err)
	}
	e.must(func(ctx context.Context) error {
		updated, err := webhook.UpdateEndpoint(ctx, owner, ep.ID, webhook.NewEndpoint{URL: r.URL + "/v2", Events: []string{"order.paid", "order.refunded"}})
		if err == nil && (updated.DisabledAt != nil || updated.URL != r.URL+"/v2" || len(updated.Events) != 2 || !updated.CreatedAt.Equal(ep.CreatedAt)) {
			t.Errorf("updated = %+v", updated)
		}
		return err
	})
	e.send(5)
	e.run()
	if len(r.Received()) != n+1 {
		t.Error("an endpoint that is enabled again gets nothing")
	}
}

func isRefused(err error, reason string) bool {
	r, ok := errors.AsType[webhook.Refused](err)
	return ok && strings.Contains(r.Reason, reason)
}

// A success in between starts the 5 days again.
func TestSuccessForgetsFailures(t *testing.T) {
	e := start(t, nil)
	_, ep := e.receiver(500, 200, 500)
	e.send(1)
	e.run()
	e.run()
	if d := e.log(ep.ID)[0]; d.Status != webhook.Succeeded || d.Attempts != 2 || d.Error != "" {
		t.Fatalf("delivery = %+v", d)
	}
	e.clock.Travel(30 * 24 * time.Hour)
	e.send(2)
	for len(e.jobs.Jobs()) > 0 {
		e.run()
	}
	if d := e.log(ep.ID)[0]; d.Status != webhook.Failed || len(e.disabled) != 0 {
		t.Errorf("delivery = %+v, disabled %+v", d, e.disabled)
	}
}

func TestGoneDisables(t *testing.T) {
	e := start(t, nil)
	_, ep := e.receiver(410)
	e.send(1)
	e.run()
	if d := e.log(ep.ID)[0]; d.Status != webhook.Failed || d.Attempts != 1 || len(e.jobs.Jobs()) != 0 {
		t.Errorf("delivery = %+v", d)
	}
	if len(e.disabled) != 1 || !strings.Contains(e.disabled[0].Reason, "410") {
		t.Errorf("disabled = %+v", e.disabled)
	}
	e.must(func(ctx context.Context) error {
		eps, err := webhook.Endpoints(ctx, owner)
		if err == nil && (len(eps) != 1 || eps[0].DisabledAt == nil) {
			t.Errorf("endpoints = %+v", eps)
		}
		return err
	})
}

func TestAnswers(t *testing.T) {
	e := start(t, map[string]string{"WEBHOOK_TIMEOUT": "300ms"})
	var followed bool
	release := make(chan struct{})
	mux := http.NewServeMux()
	mux.HandleFunc("/busy", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Retry-After", "7200")
		w.WriteHeader(503)
		_, _ = w.Write([]byte("try\nlater\x00\x1b[31m \xff" + strings.Repeat("é", 1000)))
	})
	mux.HandleFunc("/moved", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/target?token=secret", http.StatusTemporaryRedirect)
	})
	mux.HandleFunc("/target", func(http.ResponseWriter, *http.Request) { followed = true })
	mux.HandleFunc("/slow", func(http.ResponseWriter, *http.Request) { <-release })
	s := httptest.NewServer(mux)
	defer s.Close()
	defer close(release)
	down := httptest.NewServer(nil)
	down.Close()

	for _, tt := range []struct {
		url, err string
		status   int
		wait     time.Duration
	}{
		{s.URL + "/busy", "", 503, 2 * time.Hour},
		{s.URL + "/moved", "", 307, 5 * time.Second},
		{s.URL + "/slow?token=secret", "no answer within 300ms", 0, 5 * time.Second},
		{down.URL + "/?token=secret", "refused", 0, 5 * time.Second},
	} {
		ep, _ := e.endpoint(owner, tt.url)
		e.send(1)
		e.run()
		d := e.log(ep.ID)[0]
		if d.Status != webhook.Pending || !strings.Contains(d.Error, tt.err) || strings.Contains(d.Error, "secret") ||
			(d.ResponseStatus == nil) != (tt.status == 0) || tt.status != 0 && *d.ResponseStatus != tt.status {
			t.Errorf("%s: delivery = %+v", tt.url, d)
		}
		if tt.status == 503 && (!strings.HasPrefix(d.Response, "try later[31m éé") || len(d.Response) > 1024) {
			t.Errorf("response = %q", d.Response)
		}
		if wait := d.NextAttemptAt.Sub(*d.AttemptedAt); wait < tt.wait || wait > tt.wait+tt.wait/10 {
			t.Errorf("%s: waits %v, want about %v", tt.url, wait, tt.wait)
		}
		e.jobs.Reset()
		e.must(func(ctx context.Context) error { return webhook.DeleteEndpoint(ctx, owner, ep.ID) })
	}
	if followed {
		t.Error("the redirect was followed")
	}
}

func TestRotateSecret(t *testing.T) {
	e := start(t, nil)
	var header http.Header
	var body []byte
	s := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		header = r.Header
		body = make([]byte, r.ContentLength)
		_, _ = r.Body.Read(body)
	}))
	defer s.Close()
	ep, first := e.endpoint(owner, s.URL)
	verify := func(want ...bool) func(secrets ...string) {
		return func(secrets ...string) {
			t.Helper()
			e.send(1)
			e.run()
			for i, secret := range secrets {
				if err := webhook.Verify(secret, header, body); (err == nil) != want[i] {
					t.Errorf("secret %d = %v, want valid %v", i, err, want[i])
				}
			}
		}
	}
	rotate := func() (secret string) {
		t.Helper()
		e.must(func(ctx context.Context) (err error) {
			secret, err = webhook.RotateSecret(ctx, owner, ep.ID)
			return err
		})
		return secret
	}
	verify(true)(first)
	second := rotate()
	verify(true, true)(first, second)
	e.clock.Travel(23 * time.Hour)
	verify(true, true)(first, second)
	third := rotate()
	verify(false, true, true)(first, second, third)
	e.clock.Travel(25 * time.Hour)
	verify(false, false, true)(first, second, third)

	e.must(func(ctx context.Context) error {
		var stored struct{ Secret []byte }
		err := db.Table("webhook_endpoints").Select("secret").First(ctx, &stored)
		if strings.Contains(string(stored.Secret), "whsec_") {
			t.Error("the secret is stored as plain text")
		}
		return err
	})
}

func TestOwners(t *testing.T) {
	e := start(t, nil)
	r, ep := e.receiver()
	e.send(1)
	e.run()
	id := e.log(ep.ID)[0].ID
	in := webhook.NewEndpoint{URL: r.URL, Events: []string{"order.paid"}}
	for _, who := range []string{"team:2", owner} {
		for name, f := range map[string]func(ctx context.Context, endpoint, delivery string) error{
			"UpdateEndpoint": func(ctx context.Context, ep, _ string) error {
				_, err := webhook.UpdateEndpoint(ctx, who, ep, in)
				return err
			},
			"RotateSecret": func(ctx context.Context, ep, _ string) error {
				_, err := webhook.RotateSecret(ctx, who, ep)
				return err
			},
			"Deliveries": func(ctx context.Context, ep, _ string) error {
				_, err := webhook.Deliveries(ctx, who, ep, db.Page(1, 10))
				return err
			},
			"Redeliver":      func(ctx context.Context, _, id string) error { return webhook.Redeliver(ctx, who, id) },
			"DeleteEndpoint": func(ctx context.Context, ep, _ string) error { return webhook.DeleteEndpoint(ctx, who, ep) },
		} {
			endpoint, delivery := ep.ID, id
			if who == owner {
				endpoint, delivery = "ep_unknown", "dlv_unknown"
			}
			if err := e.do(func(ctx context.Context) error { return f(ctx, endpoint, delivery) }); !errors.Is(err, webhook.NotFound{}) {
				t.Errorf("%s of %s = %v", name, who, err)
			}
		}
	}
	e.must(func(ctx context.Context) error {
		eps, err := webhook.Endpoints(ctx, "team:2")
		if err == nil && (eps == nil || len(eps) != 0) {
			t.Errorf("endpoints of another owner = %+v", eps)
		}
		if _, err := webhook.Endpoints(ctx, ""); err == nil {
			t.Error("no owner is accepted")
		}
		if err := paidHook.Send(ctx, "", paid{}); err == nil {
			t.Error("Send without an owner is accepted")
		}
		return err
	})
}

func TestRedeliver(t *testing.T) {
	e := start(t, nil)
	r, ep := e.receiver(200, 500, 200)
	e.send(1)
	e.run()
	d := e.log(ep.ID)[0]
	if err := e.do(func(ctx context.Context) error {
		return db.Transaction(ctx, func(ctx context.Context) error {
			if err := webhook.Redeliver(ctx, owner, d.ID); err != nil {
				return err
			}
			return errors.New("rolled back")
		})
	}); err == nil || len(e.jobs.Jobs()) != 0 {
		t.Fatalf("Redeliver in a transaction that rolls back = %v", err)
	}
	e.must(func(ctx context.Context) error { return webhook.Redeliver(ctx, owner, d.ID) })
	if got := e.log(ep.ID)[0]; got.Status != webhook.Pending || got.Attempts != 0 {
		t.Errorf("delivery = %+v", got)
	}
	e.run()
	e.run()
	if got := e.log(ep.ID); len(got) != 1 || got[0].Status != webhook.Succeeded || got[0].Attempts != 2 {
		t.Errorf("log = %+v", got)
	}
	if got := r.Received(); len(got) != 3 || got[2].ID != got[0].ID || string(got[2].Body) != string(got[0].Body) {
		t.Errorf("received %+v", got)
	}
}

func TestJobRunsTwice(t *testing.T) {
	e := start(t, nil)
	r, ep := e.receiver(500)
	e.send(1)
	first := e.jobs.Jobs()[0]
	e.run()
	if got := queuetest.Attempt(t, e.jobs, queue.Job[any](first.Job), first.Input); got.Outcome != queue.Succeeded {
		t.Errorf("the same job again = %+v", got)
	}
	if len(r.Received()) != 1 || len(e.jobs.Jobs()) != 1 {
		t.Errorf("received %d, queued %d", len(r.Received()), len(e.jobs.Jobs()))
	}
	e.must(func(ctx context.Context) error { return webhook.DeleteEndpoint(ctx, owner, ep.ID) })
	e.run()
	if len(r.Received()) != 1 || len(e.jobs.Jobs()) != 0 {
		t.Error("a deleted endpoint gets a message")
	}
}

func TestPrune(t *testing.T) {
	e := start(t, nil)
	_, ep := e.receiver(200, 500)
	e.send(1)
	e.run()
	e.clock.Travel(20 * 24 * time.Hour)
	e.send(2) // waits for its second attempt
	e.run()
	e.jobs.Reset()
	left := func(args []string, want string, n int) {
		t.Helper()
		if out := e.CLI(append([]string{"webhook:prune"}, args...)...).OK(); !strings.Contains(string(out.Body), want) {
			t.Errorf("webhook:prune %v = %s, want %s", args, out.Body, want)
		}
		if got := len(e.log(ep.ID)); got != n {
			t.Errorf("%d deliveries left, want %d", got, n)
		}
	}
	left(nil, `"deleted": 0`, 2)
	e.clock.Travel(11 * 24 * time.Hour)
	left(nil, `"deleted": 1`, 1)
	e.must(func(ctx context.Context) error {
		n, err := db.Table("webhook_messages").Count(ctx)
		if n != 1 {
			t.Errorf("%d messages left", n)
		}
		if _, err := webhook.Prune(ctx, -time.Hour); err == nil {
			t.Error("Prune takes a negative duration")
		}
		return err
	})
	// Overdue for so long, its job is lost.
	left([]string{"--older=48h"}, `"deleted": 1`, 0)
}

func TestPruneKeepsWhatWaits(t *testing.T) {
	e := start(t, nil)
	_, ep := e.receiver(500)
	e.send(1)
	for range 9 {
		e.run()
	}
	e.must(func(ctx context.Context) error {
		n, err := webhook.Prune(ctx, time.Hour)
		if n != 0 || len(e.jobs.Jobs()) != 1 {
			t.Errorf("deleted %d", n)
		}
		return err
	})
	if d := e.log(ep.ID)[0]; d.Attempts != 9 {
		t.Errorf("delivery = %+v", d)
	}
}

func TestRefusedEndpoints(t *testing.T) {
	e := start(t, map[string]string{"WEBHOOK_ALLOW_PRIVATE": "false"})
	valid := []string{"order.paid"}
	for _, tt := range []struct {
		in     webhook.NewEndpoint
		reason string
	}{
		{webhook.NewEndpoint{URL: "http://1.1.1.1/", Events: valid}, "https"},
		{webhook.NewEndpoint{URL: "https://user:pass@1.1.1.1/", Events: valid}, "password"},
		{webhook.NewEndpoint{URL: "https://127.0.0.1/", Events: valid}, "public address"},
		{webhook.NewEndpoint{URL: "https://localhost/", Events: valid}, "public address"},
		{webhook.NewEndpoint{URL: "https://1.1.1.1/"}, "events"},
		{webhook.NewEndpoint{URL: "https://1.1.1.1/", Events: []string{"order paid"}}, "order.paid"},
		{webhook.NewEndpoint{URL: "https://1.1.1.1/", Events: slices.Repeat(valid, 101)}, "events"},
	} {
		if err := e.do(func(ctx context.Context) error {
			_, _, err := webhook.CreateEndpoint(ctx, owner, tt.in)
			return err
		}); !isRefused(err, tt.reason) {
			t.Errorf("CreateEndpoint(%+v) = %v", tt.in, err)
		}
	}
	ep, _ := e.endpoint(owner, "https://1.1.1.1/")
	if err := e.do(func(ctx context.Context) error {
		_, err := webhook.UpdateEndpoint(ctx, owner, ep.ID, webhook.NewEndpoint{URL: "https://10.0.0.1/", Events: valid})
		return err
	}); !isRefused(err, "public address") {
		t.Errorf("UpdateEndpoint = %v", err)
	}
	// As when its name changed after it was saved.
	r := webhooktest.NewReceiver(t)
	e.must(func(ctx context.Context) error {
		_, err := db.Table("webhook_endpoints").Where(db.Eq("id", ep.ID)).Update(ctx, db.Values{"url": strings.Replace(r.URL, "http:", "https:", 1)})
		return err
	})
	e.send(1)
	e.run()
	if d := e.log(ep.ID)[0]; !strings.Contains(d.Error, "not on a public address") || d.Attempts != 1 || len(r.Received()) != 0 {
		t.Errorf("delivery = %+v", d)
	}
}

// Without the key, or in a transaction whose rollback it would survive, a message waits or
// fails: it is never sent wrongly, and the customer's endpoint is not blamed.
func TestProblemsOfTheApp(t *testing.T) {
	e := start(t, map[string]string{"DATABASE_CONNECTIONS": "other", "DATABASE_OTHER_URL": databaseURL})
	r, ep := e.receiver()
	e.must(func(ctx context.Context) error {
		ctx = db.Connection(ctx, "other")
		if err := paidHook.Send(ctx, owner, paid{}); err != nil {
			t.Errorf("Send on another connection = %v", err)
		}
		return db.Transaction(ctx, func(ctx context.Context) error {
			if err := paidHook.Send(ctx, owner, paid{}); err == nil || !strings.Contains(err.Error(), "another connection") {
				t.Errorf("Send in a transaction of another connection = %v", err)
			}
			return nil
		})
	})
	e.must(func(ctx context.Context) error {
		_, err := db.Table("webhook_endpoints").Where(db.Eq("id", ep.ID)).Update(ctx, db.Values{"secret": []byte("sealed with another key")})
		return err
	})
	j := e.jobs.Jobs()[0]
	if got := queuetest.Attempt(t, e.jobs, queue.Job[any](j.Job), j.Input); got.Outcome != queue.Retrying {
		t.Errorf("a secret that can't be decrypted = %+v", got)
	}
	if d := e.log(ep.ID)[0]; d.Status != webhook.Pending || d.Attempts != 0 || len(r.Received()) != 0 {
		t.Errorf("delivery = %+v", d)
	}
	if err := e.do(func(ctx context.Context) error { return webhook.Event[paid]("order paid").Send(ctx, owner, paid{}) }); err == nil {
		t.Error("an event with a space is accepted")
	}
}

// TestWorkers delivers through the real queue, on the wall clock.
func TestWorkers(t *testing.T) {
	if !strings.HasPrefix(databaseURL, "postgres") {
		t.Skip("origo/queue needs PostgreSQL")
	}
	o := options(map[string]string{"QUEUE_POLL_INTERVAL": "100ms", "QUEUE_QUEUES": "default=2,webhooks=2", "WEBHOOK_QUEUE": "webhooks"})
	disabled := make(chan webhook.Disabled, 1)
	o.Routes = func(a *core.App) {
		a.On(webhook.EndpointDisabled).Command(func(_ context.Context, in webhook.Disabled) (core.NoOutput, core.NoErrors) {
			disabled <- in
			return core.NoOutput{}, nil
		})
	}
	o, d := dbtest.Isolate(t, o)
	app, err := origo.New(o)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = app.Close(context.Background()) }()
	r, gone := webhooktest.NewReceiver(t, 500, 200), webhooktest.NewReceiver(t, 410)
	if err := d.Setup(func(ctx context.Context) error {
		if _, err := migrate.Up(ctx, migrate.Options{Migrations: []migrate.Migration{
			{Name: "2026_01_01_000000_create_queue", Run: queue.Migrate, NoTransaction: true},
			{Name: "2026_01_02_000000_create_webhook_tables", Run: webhook.CreateTables},
		}}); err != nil {
			return err
		}
		for _, r := range []*webhooktest.Receiver{r, gone} {
			_, secret, err := webhook.CreateEndpoint(ctx, owner, webhook.NewEndpoint{URL: r.URL, Events: []string{"order.paid"}})
			if err != nil {
				return err
			}
			r.Secret(secret)
		}
		return db.Transaction(ctx, func(ctx context.Context) error { return paidHook.Send(ctx, owner, paid{OrderID: 7}) })
	}); err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithCancel(t.Context())
	served := make(chan error, 1)
	go func() { served <- app.Exec(ctx) }()
	select {
	case got := <-disabled:
		if got.Endpoint.URL != gone.URL || got.Owner != owner {
			t.Errorf("disabled = %+v", got)
		}
	case <-time.After(15 * time.Second):
		t.Error("the endpoint that answered 410 was not disabled")
	}
	for deadline := time.Now().Add(30 * time.Second); len(r.Received()) < 2 && time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
	}
	stop()
	if err := <-served; err != nil {
		t.Error(err)
	}
	got := r.Received()
	if len(got) != 2 || got[0].ID != got[1].ID || string(got[0].Body) != string(got[1].Body) {
		t.Fatalf("received %+v", got)
	}
	if a, b := got[0].Header.Get("webhook-timestamp"), got[1].Header.Get("webhook-timestamp"); a == b {
		t.Errorf("both attempts are signed at %s", a)
	}
}
