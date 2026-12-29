package webhooke2e

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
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
		Config: origo.Config{Channels: []core.Channel{cli.New(cli.Config{}), queue.New()}},
		Configure: func(cfg *origo.Config, _ *origo.Env) {
			origo.Section[db.Config](cfg).Drivers = []db.Driver{sqlite.Driver, postgres.Driver}
		},
	}
}

func start(t *testing.T, vars map[string]string) *env {
	t.Helper()
	e := &env{t: t, clock: origotest.FreezeTime(time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC))}
	o := options(vars)
	o.Register = func(a *core.App) {
		a.ON(webhook.EndpointDisabled).Command(func(_ context.Context, in webhook.Disabled) (core.NoOutput, core.NoErrors) {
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

// raw is a server that answers each request with the bytes of answer and then calls after.
func raw(t *testing.T, answer string, after func(*net.TCPConn)) (url string) {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				defer func() { _ = conn.Close() }()
				if _, err := http.ReadRequest(bufio.NewReader(conn)); err != nil {
					return
				}
				_, _ = io.WriteString(conn, answer)
				after(conn.(*net.TCPConn))
			}()
		}
	}()
	return "http://" + l.Addr().String()
}

// After a 101 the connection belongs to the caller of net/http, and no timeout ends it.
func TestSwitchingProtocolsEndsTheAttempt(t *testing.T) {
	e := start(t, map[string]string{"WEBHOOK_TIMEOUT": "300ms"})
	release := make(chan struct{})
	defer close(release)
	ep, _ := e.endpoint(owner, raw(t, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: x\r\n\r\n", func(*net.TCPConn) { <-release }))
	e.send(1)
	done := make(chan struct{})
	go func() { defer close(done); e.run() }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the attempt never ends")
	}
	if d := e.log(ep.ID)[0]; d.Status != webhook.Pending || d.Attempts != 1 || d.ResponseStatus != nil || !strings.Contains(d.Error, "switched protocols") || len(e.jobs.Jobs()) != 1 {
		t.Errorf("delivery = %+v, %d jobs", d, len(e.jobs.Jobs()))
	}
}

// The customer reads the error: it must not name the addresses of the app.
func TestErrorsHideTheNetwork(t *testing.T) {
	e := start(t, nil)
	ep, _ := e.endpoint(owner, raw(t, "", func(c *net.TCPConn) { _ = c.SetLinger(0) }))
	e.send(1)
	e.run()
	if d := e.log(ep.ID)[0]; d.Error != "the connection was closed without an answer" {
		t.Errorf("error = %q", d.Error)
	}
}

// The answer of a URL that was replaced during the attempt says nothing of the new one.
func TestOldURLAnswersAfterAnUpdate(t *testing.T) {
	e := start(t, nil)
	r := webhooktest.NewReceiver(t)
	var ep webhook.Endpoint
	old := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		e.must(func(ctx context.Context) error { //nolint:contextcheck // a command of the app, not of this request
			_, err := webhook.UpdateEndpoint(ctx, owner, ep.ID, webhook.NewEndpoint{URL: r.URL, Events: ep.Events})
			return err
		})
		w.WriteHeader(http.StatusGone)
	}))
	defer old.Close()
	ep, secret := e.endpoint(owner, old.URL)
	r.Secret(secret)
	e.send(1)
	e.run()
	if len(e.disabled) != 0 {
		t.Fatalf("disabled = %+v", e.disabled)
	}
	e.must(func(ctx context.Context) error {
		var row struct{ FailingSince, DisabledAt *time.Time }
		err := db.Table("webhook_endpoints").Select("failing_since", "disabled_at").First(ctx, &row)
		if row.FailingSince != nil || row.DisabledAt != nil {
			t.Errorf("endpoint = %+v", row)
		}
		return err
	})
	e.run()
	if d := e.log(ep.ID)[0]; d.Status != webhook.Succeeded || d.Attempts != 2 || len(r.Received()) != 1 {
		t.Errorf("delivery = %+v", d)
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

// A customer who clicks again and again gets the message once.
func TestRedeliverWhatIsQueued(t *testing.T) {
	e := start(t, nil)
	r, ep := e.receiver(200, 500)
	redeliver := func(jobs int) {
		t.Helper()
		id := e.log(ep.ID)[0].ID
		e.must(func(ctx context.Context) error { return webhook.Redeliver(ctx, owner, id) })
		if n := len(e.jobs.Jobs()); n != jobs {
			t.Fatalf("%d jobs, want %d", n, jobs)
		}
	}
	e.send(1)
	for range 4 {
		redeliver(1)
	}
	e.run()
	redeliver(1) // delivered: again
	redeliver(1)
	e.run()
	redeliver(2) // waits for its second attempt: now
	redeliver(2)
	if n := len(r.Received()); n != 2 {
		t.Errorf("received %d", n)
	}
	// As after queue:clear, or with a queue that is an hour behind.
	late := e.jobs.Jobs()
	e.jobs.Reset()
	e.clock.Travel(59 * time.Minute)
	redeliver(0)
	e.clock.Travel(2 * time.Minute)
	redeliver(1)
	redeliver(1)
	for _, j := range append(late, e.jobs.Jobs()...) {
		if got := queuetest.Attempt(t, e.jobs, queue.Job[any](j.Job), j.Input); got.Outcome != queue.Succeeded {
			t.Errorf("%+v", got)
		}
	}
	if n := len(r.Received()); n != 3 {
		t.Errorf("received %d, want one more", n)
	}
}

func TestRedeliverAtOnce(t *testing.T) {
	e, do := onPostgres(t, nil)
	_, ep := e.receiver()
	e.send(1)
	e.run()
	id := e.log(ep.ID)[0].ID
	errs := make(chan error, 8)
	for range cap(errs) {
		go func() {
			errs <- do(func(ctx context.Context) error { return webhook.Redeliver(ctx, owner, id) })
		}()
	}
	for range cap(errs) {
		if err := <-errs; err != nil {
			t.Error(err)
		}
	}
	if n := len(e.jobs.Jobs()); n != 1 {
		t.Errorf("%d jobs, want 1", n)
	}
}

// The attempt that waited when Redeliver was called doesn't come on top of the new ones.
func TestRedeliverReplacesTheRetry(t *testing.T) {
	e := start(t, nil)
	r, ep := e.receiver(500)
	e.send(1)
	e.run()
	old := e.jobs.Jobs()
	e.jobs.Reset()
	id := e.log(ep.ID)[0].ID
	e.must(func(ctx context.Context) error { return webhook.Redeliver(ctx, owner, id) })
	e.run()
	for _, j := range old {
		if got := queuetest.Attempt(t, e.jobs, queue.Job[any](j.Job), j.Input); got.Outcome != queue.Succeeded {
			t.Errorf("the replaced attempt = %+v", got)
		}
	}
	if d := e.log(ep.ID)[0]; len(r.Received()) != 2 || d.Attempts != 1 || len(e.jobs.Jobs()) != 1 {
		t.Errorf("received %d, %d jobs, delivery %+v", len(r.Received()), len(e.jobs.Jobs()), d)
	}
	e.run()
	if d := e.log(ep.ID)[0]; len(r.Received()) != 3 || d.Attempts != 2 {
		t.Errorf("received %d, delivery %+v", len(r.Received()), d)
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
	// Overdue for more than a week, its job is lost.
	left([]string{"--older=48h"}, `"deleted": 1`, 0)
}

// The worker was down for two days: a short --older doesn't lose the events.
func TestPruneKeepsWhatIsOverdue(t *testing.T) {
	e := start(t, nil)
	_, ep := e.receiver()
	e.send(1)
	e.clock.Travel(48 * time.Hour)
	e.must(func(ctx context.Context) error {
		if n, err := webhook.Prune(ctx, time.Hour); n != 0 || err != nil {
			t.Errorf("Prune = %d, %v", n, err)
		}
		return nil
	})
	e.run()
	if d := e.log(ep.ID); len(d) != 1 || d[0].Status != webhook.Succeeded {
		t.Errorf("log = %+v", d)
	}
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
		{webhook.NewEndpoint{URL: "https://1.1.1.1:99999/", Events: valid}, "port"},
		{webhook.NewEndpoint{URL: "https://bücher.example/", Events: valid}, "xn--"},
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

func create(ctx context.Context, owner string) error {
	_, _, err := webhook.CreateEndpoint(ctx, owner, webhook.NewEndpoint{URL: "https://hooks.example.com/", Events: []string{"order.paid"}})
	return err
}

// Every endpoint gets every message, so without a maximum an owner floods another server.
func TestMaxEndpoints(t *testing.T) {
	for _, tt := range []struct {
		vars map[string]string
		max  int
	}{{nil, 10}, {map[string]string{"WEBHOOK_MAX_ENDPOINTS": "2"}, 2}} {
		e := start(t, tt.vars)
		for range tt.max {
			e.must(func(ctx context.Context) error { return create(ctx, owner) })
		}
		full := func() {
			t.Helper()
			if err := e.do(func(ctx context.Context) error { return create(ctx, owner) }); !isRefused(err, fmt.Sprintf("endpoints is %d:", tt.max)) {
				t.Errorf("one more than %d = %v", tt.max, err)
			}
		}
		full()
		e.must(func(ctx context.Context) error { return create(ctx, "team:2") })
		// A disabled one counts, since UpdateEndpoint enables it again. A deleted one doesn't.
		var eps []webhook.Endpoint
		e.must(func(ctx context.Context) error {
			if _, err := db.Table("webhook_endpoints").Where(db.Eq("owner", owner)).Update(ctx, db.Values{"disabled_at": e.clock.Now()}); err != nil {
				return err
			}
			var err error
			eps, err = webhook.Endpoints(ctx, owner)
			return err
		})
		full()
		e.must(func(ctx context.Context) error {
			if err := webhook.DeleteEndpoint(ctx, owner, eps[0].ID); err != nil {
				return err
			}
			return create(ctx, owner)
		})
		full()
	}
}

// Requests at the same time don't get past the maximum, nor fail below it.
func TestMaxEndpointsAtOnce(t *testing.T) {
	_, do := onPostgres(t, nil)
	const calls = 30
	errs := make(chan error, calls)
	for i := range calls {
		go func() {
			errs <- do(func(ctx context.Context) error {
				if i%2 == 0 {
					return create(ctx, owner)
				}
				return db.Transaction(ctx, func(ctx context.Context) error { return create(ctx, owner) })
			})
		}()
	}
	created := 0
	for range calls {
		if err := <-errs; err == nil {
			created++
		} else if !isRefused(err, "endpoints is 10:") {
			t.Errorf("CreateEndpoint = %v", err)
		}
	}
	if created != 10 {
		t.Errorf("created %d endpoints, want 10", created)
	}
}

// Requests that also delete endpoints take the same slot from each other again and again.
func TestCreateAndDeleteAtOnce(t *testing.T) {
	_, do := onPostgres(t, map[string]string{"WEBHOOK_MAX_ENDPOINTS": "1"})
	replace := func(ctx context.Context) error {
		err := create(ctx, owner)
		if !isRefused(err, "") {
			return err
		}
		eps, err := webhook.Endpoints(ctx, owner)
		if err != nil || len(eps) == 0 {
			return err
		}
		if len(eps) > 1 {
			return fmt.Errorf("%d endpoints", len(eps))
		}
		if err := webhook.DeleteEndpoint(ctx, owner, eps[0].ID); !errors.Is(err, webhook.NotFound{}) {
			return err
		}
		return nil
	}
	errs := make(chan error, 20)
	for range cap(errs) {
		go func() {
			var err error
			for range 40 {
				err = errors.Join(err, do(replace))
			}
			errs <- err
		}()
	}
	for range cap(errs) {
		if err := <-errs; err != nil {
			t.Error(err)
		}
	}
}

// A transaction that can't see the endpoint in its slot fails soon, whatever the maximum is.
func TestCreateInASnapshot(t *testing.T) {
	_, do := onPostgres(t, map[string]string{"WEBHOOK_MAX_ENDPOINTS": "1000000"})
	err := do(func(ctx context.Context) error {
		ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		return db.Transaction(ctx, func(tx context.Context) error {
			if _, err := webhook.Endpoints(tx, owner); err != nil {
				return err
			}
			if err := create(ctx, owner); err != nil {
				return err
			}
			return create(tx, owner)
		}, db.Isolation(sql.LevelRepeatableRead))
	})
	if !errors.Is(err, db.ErrConflict) {
		t.Errorf("CreateEndpoint = %v, want a conflict", err)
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

// onPostgres starts an app whose commands run at the same time, unlike those of dbtest.
func onPostgres(t *testing.T, vars map[string]string) (e *env, app func(func(context.Context) error) error) {
	t.Helper()
	if !strings.HasPrefix(databaseURL, "postgres") {
		t.Skip("SQLite has one writer at a time")
	}
	e = start(t, vars)
	var ctx context.Context
	e.must(func(c context.Context) error { ctx = context.WithoutCancel(c); return nil })
	return e, func(f func(context.Context) error) error { return f(ctx) }
}

// Deleting an endpoint while an order is paid doesn't make the payment fail.
func TestDeleteDuringSend(t *testing.T) {
	e, do := onPostgres(t, nil)
	_, ep := e.receiver()
	sent := make(chan error, 1)
	if err := do(func(ctx context.Context) error {
		return db.Transaction(ctx, func(tx context.Context) error {
			if err := webhook.DeleteEndpoint(tx, owner, ep.ID); err != nil {
				return err
			}
			go func() {
				sent <- do(func(ctx context.Context) error {
					return db.Transaction(ctx, func(ctx context.Context) error { return paidHook.Send(ctx, owner, paid{OrderID: 1}) })
				})
			}()
			// Long enough for Send to read the endpoint, or to wait for this transaction.
			time.Sleep(300 * time.Millisecond)
			return nil
		})
	}); err != nil {
		t.Fatal(err)
	}
	if err := <-sent; err != nil {
		t.Fatalf("Send = %v", err)
	}
	e.run() // the delivery that slipped in does nothing
	if n := len(e.jobs.Jobs()); n != 0 {
		t.Errorf("%d jobs", n)
	}
}

// An open transaction that sent an event doesn't stop the results of other deliveries.
func TestOpenTransactionDoesNotBlockResults(t *testing.T) {
	e, do := onPostgres(t, nil)
	r, ep := e.receiver()
	e.send(1)
	jobs := e.jobs.Jobs()
	start := time.Now()
	if err := do(func(ctx context.Context) error {
		return db.Transaction(ctx, func(ctx context.Context) error {
			if err := paidHook.Send(ctx, owner, paid{OrderID: 2}); err != nil {
				return err
			}
			if got := queuetest.Attempt(t, e.jobs, queue.Job[any](jobs[0].Job), jobs[0].Input); got.Outcome != queue.Succeeded { //nolint:contextcheck // a worker, outside this transaction
				t.Errorf("the other delivery = %+v", got)
			}
			return nil
		})
	}); err != nil {
		t.Fatal(err)
	}
	if took := time.Since(start); took > 5*time.Second || len(r.Received()) != 1 {
		t.Errorf("took %v, received %d", took, len(r.Received()))
	}
	if d := e.log(ep.ID); len(d) != 2 || d[1].Status != webhook.Succeeded {
		t.Errorf("log = %+v", d)
	}
}

// TestWorkers delivers through the real queue, on the wall clock.
func TestWorkers(t *testing.T) {
	if !strings.HasPrefix(databaseURL, "postgres") {
		t.Skip("origo/queue needs PostgreSQL")
	}
	o := options(map[string]string{"QUEUE_POLL_INTERVAL": "100ms", "QUEUE_QUEUES": "default=2,webhooks=2", "WEBHOOK_QUEUE": "webhooks"})
	disabled := make(chan webhook.Disabled, 1)
	o.Register = func(a *core.App) {
		a.ON(webhook.EndpointDisabled).Command(func(_ context.Context, in webhook.Disabled) (core.NoOutput, core.NoErrors) {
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
