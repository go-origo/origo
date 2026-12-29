package billinge2e_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/auth"
	"github.com/go-origo/origo/auth/authtest"
	"github.com/go-origo/origo/billing"
	"github.com/go-origo/origo/billing/billingtest"
	"github.com/go-origo/origo/core"
	db "github.com/go-origo/origo/database"
	"github.com/go-origo/origo/database/dbtest"
	"github.com/go-origo/origo/queue"
	"github.com/go-origo/origo/queue/queuetest"
	origotest "github.com/go-origo/origo/testing"
	"github.com/go-origo/origo/web"

	"github.com/go-origo/origo/billing/internal/billinge2e"
)

// database is where the tests keep the tables.
var database = "sqlite://app.db" // dbtest gives each test a file of its own

// TestMain runs the tests on SQLite, then on PostgreSQL if there is a server.
func TestMain(m *testing.M) {
	code := m.Run()
	if dsn := os.Getenv("ORIGO_TEST_POSTGRES_DSN"); dsn != "" {
		fmt.Println("=== the same on PostgreSQL")
		database = dsn
		code = max(code, m.Run())
	}
	os.Exit(code)
}

var (
	ana = billinge2e.User{ID: 1, Name: "Ana", Email: "ana@example.com"}
	bob = billinge2e.User{ID: 2, Name: "Bob", Email: "bob@example.com"}
)

func as(u billinge2e.User) origotest.RequestOption {
	return authtest.ActingAs(context.Background(), &u)
}

type env struct {
	*origotest.Client
	t *testing.T
	d *dbtest.DB
}

// start runs the app after change on its own database.
func start(t *testing.T, o origo.Options[billinge2e.App], vars map[string]string, opts ...origotest.Option) *env {
	t.Helper()
	all := map[string]string{"DATABASE_URL": database}
	for k, v := range vars {
		all[k] = v
	}
	o.Env = origo.NewEnv(all)
	e := &env{t: t}
	o, e.d = dbtest.Isolate(t, o)
	e.Client = origotest.New(t, o, opts...)
	e.CLI("migrate", "--yes").OK()
	return e
}

// startFake runs the app with the fake provider.
func startFake(t *testing.T, vars map[string]string, opts ...origotest.Option) (*env, *billingtest.Fake) {
	t.Helper()
	o, pay := billingtest.Isolate(billinge2e.Options())
	return start(t, o, vars, opts...), pay
}

// run runs f as a command of the app.
func (e *env) run(f func(context.Context) error) {
	e.t.Helper()
	if err := e.d.Run(f); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) count(table string) (n int64) {
	e.t.Helper()
	e.run(func(ctx context.Context) (err error) { n, err = db.Table(table).Count(ctx); return err })
	return n
}

// The user code of the package documentation.
func TestSubscribe(t *testing.T) {
	c, pay := startFake(t, nil)
	user := ana

	c.HTTP("GET /reports").Status(401)
	c.HTTP("GET /reports", as(user)).Status(402)
	c.HTTP("GET /offer", as(user)).OK().JSON("discount", true)
	c.HTTP("GET /plan", as(user)).Status(402).Code("subscription_required")
	c.HTTP("POST /subscribe", as(user)).OK()
	c.HTTP("GET /reports", as(user)).Status(402)
	pay.Pay(t, user)
	c.HTTP("GET /reports", as(user)).OK()
	c.HTTP("GET /offer", as(user)).OK().JSON("discount", false)
	c.HTTP("GET /plan", as(user)).OK().JSON("trial", true).JSON("pro", true).JSON("status", "trialing")

	c.HTTP("GET /reports", as(bob)).Status(402)
	c.HTTP("POST /subscribe", as(user)).Status(409).Code("already_subscribed")
}

// The trial of the package documentation is for customers who never had a subscription.
func TestOneTrial(t *testing.T) {
	c, pay := startFake(t, nil)
	for i, trial := range []bool{true, false} {
		c.HTTP("POST /subscribe", as(ana)).OK()
		pay.Pay(t, ana)
		c.HTTP("GET /plan", as(ana)).OK().JSON("trial", trial)
		c.run(func(ctx context.Context) error {
			if list, err := billing.For(ana).Invoices(ctx); err != nil || len(list) != i {
				t.Errorf("Invoices = %+v, %v, want %d", list, err, i)
			}
			return billing.For(ana).CancelNow(ctx)
		})
	}
}

type team struct{ id string }

func (t team) BillingCustomer() billing.Customer { return billing.Customer{ID: "team:" + t.id} }

// Users and teams can both pay: the prefix keeps user 1 and team 1 apart.
func TestCustomersOfTwoModels(t *testing.T) {
	c, pay := startFake(t, nil)
	c.subscribe(pay, ana, "pro")
	c.run(func(ctx context.Context) error {
		account := billing.For(team{"1"})
		if subs, err := account.Subscriptions(ctx); err != nil || len(subs) != 0 {
			t.Errorf("the team has the subscriptions %+v, %v of the user", subs, err)
		}
		portal, err := account.Portal(ctx)
		if err != nil {
			return err
		}
		u, err := url.Parse(portal.URL)
		if err != nil {
			return err
		}
		c.HTTP("GET " + u.EscapedPath()).OK()
		return nil
	})
}

func TestDecline(t *testing.T) {
	c, pay := startFake(t, nil)
	c.HTTP("POST /subscribe", as(ana)).OK()
	pay.Decline(t, ana)
	c.HTTP("GET /reports", as(ana)).Status(402)
	c.HTTP("POST /subscribe", as(ana)).OK()
	pay.Pay(t, ana)
	c.HTTP("GET /reports", as(ana)).OK()
}

// subscribe subscribes who to price without a trial.
func (e *env) subscribe(pay *billingtest.Fake, who billinge2e.User, price string) {
	e.t.Helper()
	e.run(func(ctx context.Context) error {
		_, err := billing.For(who).NewSubscription(price).AllowMultiple().Checkout(ctx)
		return err
	})
	pay.Pay(e.t, who)
}

func (e *env) subscription(who billinge2e.User) (s *billing.Subscription) {
	e.t.Helper()
	e.run(func(ctx context.Context) (err error) { s, err = billing.For(who).Subscription(ctx); return err })
	return s
}

func TestLifecycle(t *testing.T) {
	clock := origotest.FreezeTime(time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC))
	c, pay := startFake(t, nil, origotest.WithClock(clock))
	if s := c.subscription(ana); s != nil {
		t.Fatalf("Subscription = %+v before any", s)
	}
	c.HTTP("POST /subscribe", as(ana)).OK()
	pay.Pay(t, ana)
	if s := c.subscription(ana); !s.OnTrial() || s.Recurring() || s.Canceled() {
		t.Errorf("on trial the subscription is %+v", s)
	}
	pay.EndTrial(t, ana)
	if s := c.subscription(ana); s.OnTrial() || !s.Recurring() {
		t.Errorf("after the trial the subscription is %+v", s)
	}

	pay.FailPayment(t, ana)
	c.HTTP("GET /reports", as(ana)).Status(402)
	c.HTTP("POST /subscribe", as(ana)).Status(409) // the provider still bills the old one
	if s := c.subscription(ana); !s.PastDue() || s.Recurring() {
		t.Errorf("after a failed renewal the subscription is %+v", s)
	}
	pay.Renew(t, ana)
	c.HTTP("GET /reports", as(ana)).OK()

	pay.CancelInPortal(t, ana)
	if s := c.subscription(ana); !s.Canceled() || !s.OnGracePeriod() || s.Ended() || s.Recurring() {
		t.Errorf("in the grace period the subscription is %+v", s)
	}
	c.HTTP("GET /reports", as(ana)).OK()
	clock.Travel(32 * 24 * time.Hour) // no webhook is needed for the end
	c.HTTP("GET /reports", as(ana)).Status(402)
	if s := c.subscription(ana); !s.Ended() || s.OnGracePeriod() {
		t.Errorf("after the grace period the subscription is %+v", s)
	}
	c.HTTP("POST /subscribe", as(ana)).OK()
	pay.Pay(t, ana)
	c.HTTP("GET /reports", as(ana)).OK()
	pay.CancelInPortal(t, ana)
	pay.Renew(t, ana)
	if s := c.subscription(ana); !s.Ended() {
		t.Errorf("after the end of the period the subscription is %+v", s)
	}
}

func TestKeepPastDue(t *testing.T) {
	c, pay := startFake(t, map[string]string{"BILLING_KEEP_PAST_DUE": "true"})
	c.subscribe(pay, ana, "pro")
	pay.FailPayment(t, ana)
	c.HTTP("GET /reports", as(ana)).OK()
}

func TestChangeSubscription(t *testing.T) {
	c, pay := startFake(t, map[string]string{"BILLING_PRICES": "pro=price_1,pro=price_0,team=price_2"})
	fails := func(want error, f func(context.Context) error) {
		t.Helper()
		c.run(func(ctx context.Context) error {
			if err := f(ctx); !errors.Is(err, want) {
				t.Errorf("error = %v, want %v", err, want)
			}
			return nil
		})
	}
	account := billing.For(ana)
	fails(billing.ErrNoSubscription, func(ctx context.Context) error { return account.Cancel(ctx) })
	c.subscribe(pay, ana, "pro")
	fails(billing.ErrNoSubscription, func(ctx context.Context) error { return account.Resume(ctx) })
	fails(billing.ErrNoSubscription, func(ctx context.Context) error { return account.Cancel(ctx, "team") })

	c.run(func(ctx context.Context) error { return account.Cancel(ctx) })
	if s := c.subscription(ana); !s.OnGracePeriod() || !s.HasPrice("pro") {
		t.Fatalf("after Cancel the subscription is %+v", s)
	}
	c.run(func(ctx context.Context) error { return account.Resume(ctx) })
	c.run(func(ctx context.Context) error { return account.Swap(ctx, "team") })
	c.HTTP("GET /reports", as(ana)).Status(402) // reports are for pro
	c.HTTP("GET /plan", as(ana)).OK().JSON("pro", false).JSON("ends_at", nil)

	c.subscribe(pay, ana, "pro")
	c.HTTP("GET /reports", as(ana)).OK()
	c.run(func(ctx context.Context) error {
		if err := account.CancelNow(ctx); err == nil || !strings.Contains(err.Error(), "several subscriptions") {
			t.Errorf("CancelNow of one of two = %v", err)
		}
		if err := account.CancelNow(ctx, "team"); err != nil {
			return err
		}
		subs, err := account.Subscriptions(ctx)
		if err != nil || len(subs) != 2 || !subs[0].HasPrice("pro") || !subs[1].Ended() {
			t.Errorf("Subscriptions = %+v, %v", subs, err)
		}
		pro, err := account.Subscribed(ctx, "pro")
		if err != nil {
			return err
		}
		if team, err := account.Subscribed(ctx, "team"); !pro || team || err != nil {
			t.Errorf("Subscribed = %t to pro, %t to team, %v", pro, team, err)
		}
		return nil
	})
}

// Two checkouts open at the same time can both be paid: the price does not tell them apart.
func TestChangeOneOfTheSamePrice(t *testing.T) {
	c, pay := startFake(t, nil)
	c.subscribe(pay, bob, "pro")
	c.subscribe(pay, ana, "pro")
	c.subscribe(pay, ana, "pro")
	other := c.subscription(bob).ID
	c.run(func(ctx context.Context) error {
		account := billing.For(ana)
		for name, change := range map[string]func(context.Context, ...string) error{"Cancel": account.Cancel, "CancelNow": account.CancelNow} {
			if err := change(ctx, "pro"); err == nil || !strings.Contains(err.Error(), "ID") {
				t.Errorf("%s of one of two = %v, want an error that asks for the ID", name, err)
			}
			if err := change(ctx, other); !errors.Is(err, billing.ErrNoSubscription) {
				t.Errorf("%s of somebody else's = %v, want ErrNoSubscription", name, err)
			}
		}
		get := func() (first, second billing.Subscription) {
			t.Helper()
			subs, err := account.Subscriptions(ctx)
			if err != nil || len(subs) != 2 {
				t.Fatalf("Subscriptions = %+v, %v, want two", subs, err)
			}
			return subs[1], subs[0]
		}
		first, _ := get()
		if err := account.Cancel(ctx, first.ID); err != nil {
			t.Fatal(err)
		}
		first, second := get()
		if !first.OnGracePeriod() || second.Canceled() {
			t.Errorf("after Cancel the subscriptions are %+v and %+v", first, second)
		}
		if err := account.Resume(ctx, first.ID); err != nil {
			t.Fatal(err)
		}
		if err := account.Swap(ctx, "team", second.ID); err != nil {
			t.Fatal(err)
		}
		if first, second = get(); first.Canceled() || !first.HasPrice("pro") || !second.HasPrice("team") {
			t.Errorf("after Resume and Swap the subscriptions are %+v and %+v", first, second)
		}
		if err := account.CancelNow(ctx, first.ID); err != nil {
			t.Fatal(err)
		}
		if first, second = get(); !first.Ended() || second.Ended() {
			t.Errorf("after CancelNow the subscriptions are %+v and %+v", first, second)
		}
		return nil
	})
	if bobs := c.subscription(bob); bobs.Canceled() {
		t.Errorf("the subscription of somebody else is %+v", bobs)
	}
}

func TestInvoices(t *testing.T) {
	c, pay := startFake(t, nil)
	c.subscribe(pay, ana, "pro")
	c.run(func(ctx context.Context) error {
		list, err := billing.For(ana).Invoices(ctx)
		if err != nil || len(list) != 1 || !list[0].Paid || list[0].Total != 1000 || list[0].Currency != "USD" {
			t.Fatalf("Invoices = %+v, %v", list, err)
		}
		if u, err := billing.For(ana).InvoiceURL(ctx, list[0].ID); u == "" || err != nil {
			t.Errorf("InvoiceURL = %q, %v", u, err)
		}
		if _, err := billing.For(bob).InvoiceURL(ctx, list[0].ID); !errors.Is(err, billing.ErrInvoiceNotFound) {
			t.Errorf("InvoiceURL for somebody else = %v", err)
		}
		if list, err := billing.For(bob).Invoices(ctx); list == nil || len(list) != 0 || err != nil {
			t.Errorf("Invoices of somebody without any = %v, %v", list, err)
		}
		return nil
	})
}

var fulfil = queue.Job[billing.CompletedCheckout]("orders.fulfil")

func TestPaymentReachesTheQueue(t *testing.T) {
	o, pay := billingtest.Isolate(billinge2e.Options())
	o.Channels = append(o.Channels, queue.New())
	routes := o.Register
	o.Register = func(a *billinge2e.App) {
		routes(a)
		a.QUEUE(fulfil.Name(), queue.When(billing.CheckoutCompleted)).Command(func(context.Context, billing.CompletedCheckout) (core.NoOutput, core.NoErrors) {
			return core.NoOutput{}, nil
		})
	}
	o, jobs := queuetest.Isolate(o)
	c := start(t, o, nil)
	c.HTTP("POST /orders", as(ana), origotest.JSON(map[string]any{"order_id": "42", "quantity": 3})).OK()
	pay.Pay(t, ana)
	queuetest.AssertDispatched(t, jobs, fulfil, func(in billing.CompletedCheckout) bool {
		return in.Customer == "1" && in.Reference == "42" && in.Quantity == 3 && in.Price == "credits" && !in.Subscription && in.Total == 3000 && in.Currency == "USD"
	})
}

func TestPages(t *testing.T) {
	c, _ := startFake(t, map[string]string{"BILLING_RETURN_URL": "https://app.example.com/billing?tab=plan"})
	path := func(raw string) string {
		t.Helper()
		u, err := url.Parse(raw)
		if err != nil || u.Host != "localhost:8080" {
			t.Fatalf("the page is at %q, %v", raw, err)
		}
		return u.EscapedPath()
	}
	checkout := func() string {
		t.Helper()
		var out billinge2e.SubscribeOutput
		c.HTTP("POST /subscribe", as(ana)).OK().Decode(&out)
		return path(out.URL)
	}
	contains := func(page string, want ...string) {
		t.Helper()
		body := string(c.HTTP("GET " + page).OK().Body)
		for _, s := range want {
			if !strings.Contains(body, s) {
				t.Errorf("the page lacks %q:\n%s", s, body)
			}
		}
	}

	page := checkout()
	contains(page, "Subscription to pro, 14 days of trial", page+"/pay", page+"/decline")
	c.HTTP("POST "+page+"/pay", origotest.Header("Origin", "https://evil.example")).Status(403)
	c.HTTP("POST "+page+"/decline").Status(303).Header("Location", "https://app.example.com/billing?checkout=canceled&tab=plan")
	contains(page, "This checkout is declined.")
	c.HTTP("GET /reports", as(ana)).Status(402)

	page = checkout()
	c.HTTP("POST "+page+"/pay").Status(303).Header("Location", "https://app.example.com/billing?checkout=success&tab=plan")
	c.HTTP("POST " + page + "/pay").Status(500) // only once
	c.HTTP("GET /reports", as(ana)).OK()
	c.HTTP("GET /billing/fake/checkout/unknown").Status(404)

	var portal billing.Portal
	c.run(func(ctx context.Context) (err error) { portal, err = billing.For(ana).Portal(ctx); return err })
	page = path(portal.URL)
	contains(page, "trialing", "https://app.example.com/billing?tab=plan")
	c.HTTP("POST " + page + "/" + c.subscription(ana).ID + "/cancel").Status(303)
	contains(page, "ends 20")
	if s := c.subscription(ana); !s.OnGracePeriod() {
		t.Errorf("after the portal the subscription is %+v", s)
	}
}

// localApp returns a function that starts the app with the fake as origo dev does, each time as
// another process: with a fake of its own on the same database.
func localApp(t *testing.T) (boot func() *origotest.Client) {
	t.Helper()
	if database != "sqlite://app.db" {
		t.Skip("the database does not matter")
	}
	file := "sqlite://" + filepath.Join(t.TempDir(), "app.db")
	boot = func() *origotest.Client {
		o := billinge2e.Options()
		o.Env = origo.NewEnv(map[string]string{"APP_ENV": "local", "DATABASE_URL": file})
		routes := o.Register
		o.Register = func(a *billinge2e.App) {
			routes(a)
			for name, change := range map[string]func(billing.Account, context.Context) error{
				"cancel":     func(a billing.Account, ctx context.Context) error { return a.Cancel(ctx) },
				"cancel-now": func(a billing.Account, ctx context.Context) error { return a.CancelNow(ctx) },
				"sync":       billing.Account.Sync,
			} {
				a.HTTP("POST /" + name).Command(func(ctx context.Context, in billinge2e.SubscribeInput) (core.NoOutput, core.NoErrors) {
					err := change(billing.For(in.User), ctx)
					return core.NoOutput{}, err
				})
			}
		}
		return origotest.New(t, o)
	}
	boot().CLI("migrate", "--yes").OK()
	return boot
}

// openCheckout subscribes ana and returns the path of the checkout.
func openCheckout(c *origotest.Client) string {
	var out billinge2e.SubscribeOutput
	c.HTTP("POST /subscribe", as(ana)).OK().Decode(&out)
	return regexp.MustCompile(`/billing/fake/.*`).FindString(out.URL)
}

// The fake outlives a restart of the app, as origo dev makes all the time.
func TestFakeAfterRestart(t *testing.T) {
	boot := localApp(t)
	page := openCheckout(boot())
	c := boot()
	c.HTTP("POST " + page + "/pay").Status(303)

	c = boot()
	if body := string(c.HTTP("GET " + page).OK().Body); !strings.Contains(body, "This checkout is paid.") {
		t.Errorf("after a restart the page of a paid checkout is\n%s", body)
	}
	c.HTTP("GET /reports", as(ana)).OK()
	c.HTTP("POST /cancel", as(ana)).OK()
	c.HTTP("GET /reports", as(ana)).OK()
	var plan struct {
		EndsAt *time.Time `json:"ends_at"`
	}
	c.HTTP("GET /plan", as(ana)).OK().Decode(&plan)
	if plan.EndsAt == nil || time.Until(*plan.EndsAt).Round(24*time.Hour) != 14*24*time.Hour {
		t.Errorf("after a restart Cancel ends the trial at %v", plan.EndsAt)
	}
}

// A command on the CLI or in a worker has a fake of its own.
func TestFakeInSeveralProcesses(t *testing.T) {
	boot := localApp(t)
	server, worker := boot(), boot()
	for range 2 {
		server.HTTP("POST " + openCheckout(worker) + "/pay").Status(303)
		worker.HTTP("GET /reports", as(ana)).OK()
		worker.HTTP("POST /subscribe", as(ana)).Status(409)
		worker.HTTP("POST /cancel-now", as(ana)).OK()
		server.HTTP("POST /sync", as(ana)).OK()
		server.HTTP("GET /reports", as(ana)).Status(402)
	}
	if body := string(server.HTTP("GET /billing/fake/portal/cus_1").OK().Body); strings.Count(body, "canceled") != 2 {
		t.Errorf("the portal shows\n%s", body)
	}
}

// As a real provider does, the fake sends an event again that the app did not take.
func TestFakeSendsAgain(t *testing.T) {
	o, pay := billingtest.Isolate(billinge2e.Options())
	routes := o.Register
	var completed []string
	o.Register = func(a *billinge2e.App) {
		routes(a)
		a.ON(billing.CheckoutCompleted).Command(func(_ context.Context, in billing.CompletedCheckout) (core.NoOutput, core.NoErrors) {
			completed = append(completed, in.ID)
			return core.NoOutput{}, nil
		})
	}
	c := start(t, o, nil)
	rename := func(from, to string) {
		c.run(func(ctx context.Context) error {
			_, err := db.Exec(ctx, "ALTER TABLE "+from+" RENAME TO "+to)
			return err
		})
	}
	page := openCheckout(c.Client)
	rename("billing_events", "missing")
	body := string(c.HTTP("POST " + page + "/pay").Status(500).Body)
	if !strings.Contains(body, "answered 500") || !strings.Contains(body, page+`/pay"><button>Send it again`) {
		t.Errorf("after a failed webhook the page is\n%s", body)
	}
	c.HTTP("POST " + page + "/decline").Status(500)
	c.HTTP("GET /reports", as(ana)).Status(402)
	rename("missing", "billing_events")
	c.HTTP("POST " + page + "/pay").Status(303)
	c.HTTP("GET /reports", as(ana)).OK()
	if len(completed) != 1 || c.count("billing_subscriptions") != 1 {
		t.Errorf("completed %q with %d subscriptions, want one", completed, c.count("billing_subscriptions"))
	}
	if body := string(c.HTTP("GET " + page).OK().Body); strings.Contains(body, "Send it again") {
		t.Errorf("after the webhook the page is\n%s", body)
	}

	c.HTTP("POST /orders", as(ana), origotest.JSON(map[string]any{"order_id": "42", "quantity": 1})).OK()
	pay.Pay(t, ana)
	if len(completed) != 2 {
		t.Errorf("completed %q, want two", completed)
	}
}

// A list of prices is checked with the fake too, so that a typo does not wait for production.
func TestFakeKnowsTheListedPrices(t *testing.T) {
	c, _ := startFake(t, map[string]string{"BILLING_PRICES": "pro=price_1"})
	c.HTTP("POST /subscribe", as(ana)).OK()
	c.HTTP("POST /orders", as(ana), origotest.JSON(map[string]any{"order_id": "42", "quantity": 1})).Status(500)

	o, _ := billingtest.Isolate(billinge2e.Options())
	o.Env = origo.NewEnv(map[string]string{"DATABASE_URL": "sqlite://:memory:", "BILLING_PRICES": "team=price_2"})
	if _, err := origo.New(o); err == nil || !strings.Contains(err.Error(), `BILLING_PRICES has no price named "pro"`) {
		t.Errorf("New with WithSubscription(\"pro\") = %v", err)
	}
}

func TestMistakes(t *testing.T) {
	without := func(change func(*billinge2e.App)) origo.Options[billinge2e.App] {
		o, _ := billingtest.Isolate(billinge2e.Options())
		o.Register = change
		return o
	}
	c := start(t, without(func(a *billinge2e.App) { a.HTTP("POST /subscribe").Command(billinge2e.Subscribe) }), nil)
	c.run(func(ctx context.Context) error {
		if _, err := billing.For(ana).NewPayment("credits").Checkout(ctx); err == nil || !strings.Contains(err.Error(), "no route receives the webhooks") {
			t.Errorf("Checkout without a webhook = %v", err)
		}
		if _, err := billing.For(billinge2e.User{}).Subscriptions(ctx); err != nil {
			t.Errorf("Subscriptions of ID 0 = %v", err)
		}
		if _, err := billing.For(nobody{}).Subscribed(ctx); err == nil {
			t.Error("a customer without an ID was accepted")
		}
		return nil
	})

	c, _ = startFake(t, nil)
	c.run(func(ctx context.Context) error {
		for name, err := range map[string]error{
			"negative trial": second(billing.For(ana).NewSubscription("pro").TrialDays(-1).Checkout(ctx)),
			"no quantity":    second(billing.For(ana).NewPayment("credits").Quantity(0).Checkout(ctx)),
			"no price":       second(billing.For(ana).NewPayment("").Checkout(ctx)),
			"return to":      second(billing.For(ana).NewSubscription("pro").ReturnTo("javascript:alert(1)").Checkout(ctx)),
		} {
			if err == nil {
				t.Errorf("%s: the checkout opened", name)
			}
		}
		return nil
	})
	if n := c.count("billing_customers"); n != 0 {
		t.Errorf("the mistakes made %d customers", n)
	}
}

type nobody struct{}

func (nobody) BillingCustomer() billing.Customer { return billing.Customer{} }

func second[T any](_ T, err error) error { return err }

func TestPrune(t *testing.T) {
	clock := origotest.FreezeTime(time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC))
	c, pay := startFake(t, nil, origotest.WithClock(clock))
	c.subscribe(pay, ana, "pro")
	clock.Travel(91 * 24 * time.Hour)
	pay.Renew(t, ana)
	c.CLI("billing:prune").OK()
	if n := c.count("billing_events"); n != 1 {
		t.Errorf("%d events are left, want the last one", n)
	}
}

// server serves a over HTTP with ana logged in.
func server(t *testing.T, a *billinge2e.App) *httptest.Server {
	t.Helper()
	h, err := web.Handler(a)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.ServeHTTP(w, r.WithContext(auth.WithUser(r.Context(), &ana)))
	}))
	t.Cleanup(srv.Close)
	return srv
}
