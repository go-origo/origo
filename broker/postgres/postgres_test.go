package postgres_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/broker/postgres"
	"github.com/go-origo/origo/core"
)

// dsn is the server of ORIGO_TEST_POSTGRES_DSN, with an application_name that
// names the connections of this test.
func dsn(t *testing.T) (url, app string) {
	t.Helper()
	url = os.Getenv("ORIGO_TEST_POSTGRES_DSN")
	if url == "" {
		t.Skip("ORIGO_TEST_POSTGRES_DSN is not set")
	}
	app = fmt.Sprintf("origo_broker_%d", time.Now().UnixNano())
	sep := "?"
	if strings.Contains(url, "?") {
		sep = "&"
	}
	return url + sep + "application_name=" + app, app
}

// channel is a channel no other test run uses.
func channel() string { return fmt.Sprintf("origo_test_%d", time.Now().UnixNano()) }

func open(t *testing.T, url, ch string) *postgres.Broker {
	t.Helper()
	b, err := postgres.Open(url, ch)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = b.Close() })
	return b
}

type inbox chan string

func (in inbox) deliver(data []byte) { in <- string(data) }

func (in inbox) want(t *testing.T, want string) {
	t.Helper()
	select {
	case got := <-in:
		if got != want {
			t.Fatalf("got %q, want %q", got, want)
		}
	case <-time.After(10 * time.Second):
		t.Fatalf("%q was not delivered", want)
	}
}

func (in inbox) none(t *testing.T) {
	t.Helper()
	select {
	case got := <-in:
		t.Fatalf("unexpected delivery %q", got)
	case <-time.After(200 * time.Millisecond):
	}
}

func subscribe(t *testing.T, b *postgres.Broker, topic string) inbox {
	t.Helper()
	in := make(inbox, 16)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	unsub, err := b.Subscribe(ctx, topic, in.deliver)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(unsub)
	return in
}

// TestInstances runs two brokers on one channel and a third on another: events
// cross instances on a channel and never between channels.
func TestInstances(t *testing.T) {
	url, _ := dsn(t)
	ch := channel()
	a, b, other := open(t, url, ch), open(t, url, ch), open(t, url, ch+"_other")
	inA, inB, inOther := subscribe(t, a, "created/7"), subscribe(t, b, "created/7"), subscribe(t, other, "created/7")
	if err := b.Publish(t.Context(), "created/7", []byte(`{"text":"hi"}`)); err != nil {
		t.Fatal(err)
	}
	inA.want(t, `{"text":"hi"}`)
	inB.want(t, `{"text":"hi"}`)
	inOther.none(t)

	if err := a.Publish(t.Context(), "t", []byte(strings.Repeat("x", 8000))); !errors.Is(err, postgres.ErrPayloadTooLarge) {
		t.Fatal(err)
	}
	// The largest payload PostgreSQL accepts.
	big := strings.Repeat("x", 7999-len("1:t"))
	if err := a.Publish(t.Context(), "t", []byte(big)); err != nil {
		t.Fatal(err)
	}
}

// TestReconnect kills the broker's connections on the server: the broker listens
// again and delivers what is published afterwards.
func TestReconnect(t *testing.T) {
	url, app := dsn(t)
	b := open(t, url, channel())
	in := subscribe(t, b, "t")

	admin, err := pgx.Connect(t.Context(), os.Getenv("ORIGO_TEST_POSTGRES_DSN"))
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close(context.Background())
	if _, err := admin.Exec(t.Context(), "SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE application_name = $1", app); err != nil {
		t.Fatal(err)
	}

	// Publish until a notification gets through the new connection.
	deadline := time.Now().Add(15 * time.Second)
	for {
		_ = b.Publish(t.Context(), "t", []byte("back"))
		select {
		case got := <-in:
			if got != "back" {
				t.Fatalf("got %q", got)
			}
			return
		case <-time.After(200 * time.Millisecond):
		}
		if time.Now().After(deadline) {
			t.Fatal("no delivery after the connection was killed")
		}
	}
}

// TestTwoApps runs two origo apps on one channel: a broadcast event dispatched
// on B reaches subscribers of A on its topic, and A's own listener does not run.
func TestTwoApps(t *testing.T) {
	url, _ := dsn(t)
	type note struct {
		Text string `json:"text"`
	}
	created := core.KeyedEvent[note]("created")
	ch := channel()
	var listened [2]atomic.Int64
	brokers := [2]*postgres.Broker{open(t, url, ch), open(t, url, ch)}
	newApp := func(i int) *core.App {
		app, err := origo.New(origo.Options[core.App]{
			Env:    origo.NewEnv(nil),
			Config: origo.Config{Broker: brokers[i], Broadcast: []core.EventSpec{created}},
			Register: func(a *core.App) {
				a.ON(created).Command(func(context.Context, note) (core.NoOutput, core.NoErrors) {
					listened[i].Add(1)
					return core.NoOutput{}, nil
				})
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		return app
	}
	newApp(0)
	appB := newApp(1)

	in, other := subscribe(t, brokers[0], "created/7"), subscribe(t, brokers[0], "created/8")
	if err := created.Dispatch(core.WithEvents(t.Context(), appB.Events()), "7", note{"hi"}); err != nil {
		t.Fatal(err)
	}
	in.want(t, `{"text":"hi"}`)
	other.none(t)
	if listened[0].Load() != 0 || listened[1].Load() != 1 {
		t.Fatalf("listeners ran A=%d B=%d times", listened[0].Load(), listened[1].Load())
	}
}
