package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"example.com/topic"
	"github.com/gowuwu/gowuwu"
	"github.com/gowuwu/gowuwu/cli"
	"github.com/gowuwu/gowuwu/cron"
	"github.com/gowuwu/gowuwu/web"
)

func freeAddr(t *testing.T) string {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().String()
}

// memory is a broker for tests.
type memory struct {
	ready chan func(topic.Message) ([]string, error)
}

func (m memory) Subscribe(ctx context.Context, topics []string, h topic.Handler) error {
	m.ready <- func(msg topic.Message) (out []string, err error) {
		err = h(ctx, msg, func(b []byte) error { out = append(out, string(b)); return nil })
		return
	}
	<-ctx.Done()
	return nil
}

type All struct {
	gowuwu.App[All]
	web.Routes[All]
	cli.CommandLine[All]
	cron.Jobs[All]
	topic.Topics[All]
}

// HTTP, cron and a third-party channel run together, really, with Exec.
func TestRunAll(t *testing.T) {
	var n atomic.Int32
	create := func(c *gowuwu.Ctx[NewTodo]) (Todo, error) { return Todo{Title: c.In.Title}, nil }
	addr, broker := freeAddr(t), memory{make(chan func(topic.Message) ([]string, error), 1)}
	app := gowuwu.NewApp[All](web.Config{Addr: addr}, topic.Config{Broker: broker})
	app.Add(func(c *gowuwu.Ctx[none]) (gowuwu.NoOutput, error) { n.Add(1); return nil, nil }).
		Name("tick").Cron("@every 5ms")
	app.Add(create).Name("create").Post("/todos").Topic("todos.new")
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- app.Exec(ctx) }()

	send := <-broker.ready
	if out, err := send(topic.Message{Topic: "todos.new", Data: []byte(`{"title":" Milk "}`)}); err != nil || !strings.Contains(out[0], `"title":"Milk"`) {
		t.Error(out, err)
	}
	var res *http.Response
	var err error
	for range 100 {
		if res, err = http.Post("http://"+addr+"/todos", "application/json", strings.NewReader(`{"title":"web"}`)); err == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != 200 || !strings.Contains(string(b), `"web"`) {
		t.Error(res.Status, string(b))
	}
	for n.Load() < 3 {
		time.Sleep(time.Millisecond)
	}
	cancel()
	if err := <-done; err != nil {
		t.Error("shutdown:", err)
	}
}

// One failing part stops the others, and Exec returns its error.
func TestRunFails(t *testing.T) {
	broken := errors.New("broken worker")
	app := web.New(web.Config{Addr: freeAddr(t)})
	app.Add(version).Get("/")
	app.Start(func(context.Context, []*gowuwu.Command) error { return broken })
	if err := app.Exec(t.Context()); !errors.Is(err, broken) {
		t.Error(err)
	}
	// Without channels, a worker alone is enough, and Exec ends with it.
	ran := false
	worker := gowuwu.New()
	worker.Start(func(context.Context, []*gowuwu.Command) error { ran = true; return nil })
	if err := worker.Exec(t.Context()); err != nil || !ran {
		t.Error(err, ran)
	}
	// A busy port is an error too.
	l, _ := net.Listen("tcp", "127.0.0.1:0")
	defer l.Close()
	app = web.New(web.Config{Addr: l.Addr().String()})
	app.Add(version).Get("/")
	if err := app.Exec(t.Context()); err == nil || !strings.Contains(err.Error(), "address already in use") {
		t.Error(err)
	}
}

// Only a CLI: without arguments it prints the help.
func TestRunOnlyCLI(t *testing.T) {
	var out bytes.Buffer
	cli.Out = &out
	app := gowuwu.NewApp[All]()
	app.Add(version).CLI()
	if err := app.Exec(t.Context()); err != nil || !strings.Contains(out.String(), "version") {
		t.Error(err, out.String())
	}
	t.Log(app.Exec(t.Context(), "nope"))
}

// ---- the third-party channel does everything that HTTP does ----------------

type Event struct {
	User string `key:""` // from the message key, with the package's own tag
	Text string `validate:"required"`
}

type TopicApp struct {
	gowuwu.App[TopicApp]
	topic.Topics[TopicApp]
}

func TestThirdParty(t *testing.T) {
	errBusy := gowuwu.Conflict("busy").With(topic.Retry(true))
	order := ""
	mark := func(s string) func(topic.Handler) topic.Handler {
		return func(h topic.Handler) topic.Handler {
			return func(ctx context.Context, m topic.Message, reply func([]byte) error) error {
				order += s
				return h(ctx, m, reply)
			}
		}
	}
	app := gowuwu.NewApp[TopicApp]()
	app.Intercept(mark("1"))
	app.Add(version).Topic("version")
	g := app.Group().TopicPrefix("events.").Intercept(mark("2"))
	g.Add(func(c *gowuwu.Ctx[Event]) (string, error) {
		if c.In.Text == "busy" {
			return "", errBusy
		}
		return c.In.User + c.In.Text + c.Meta("trace"), nil
	}).Name("events.add").Topic("add").Errors(errBusy)
	g.Add(func(c *gowuwu.Ctx[none]) (gowuwu.Stream[int], error) {
		return func(yield func(int, error) bool) { _ = yield(1, nil) && yield(2, nil) }, nil
	}).Name("events.all").Topic("all")
	g.Group().Wrap(deny).Subscribe("raw", func(context.Context, topic.Message, func([]byte) error) error {
		t.Error("the rule was skipped")
		return nil
	})
	h, err := app.Receiver()
	if err != nil {
		t.Fatal(err)
	}
	send := func(h topic.Handler, name, key, data string) string {
		got := ""
		err := h(t.Context(), topic.Message{Topic: name, Key: key, Headers: map[string]string{"trace": "!"}, Data: []byte(data)},
			func(b []byte) error { got += string(b); return nil })
		return fmt.Sprint(got, " ", err, " ", topic.ShouldRetry(err))
	}
	for _, c := range [][4]string{
		{"events.add", "ada", `{"text":"hi"}`, `"adahi!" <nil> false`},
		{"events.add", "ada", `{"text":"busy"}`, ` busy true`},
		{"events.add", "ada", `{"text":"hi","user":"root"}`, " the input is not valid\n  user is not a known field false"},
		{"events.add", "ada", `{}`, " the input is not valid\n  text is required false"},
		{"events.all", "", ``, `12 <nil> false`},
		{"events.raw", "", ``, ` denied false`},
		{"version", "", ``, `"1.2" <nil> false`},
		{"nope", "", ``, ` topic: nothing is connected to "nope" false`},
	} {
		if got := send(h, c[0], c[1], c[2]); got != c[3] {
			t.Errorf("%s: %q, want %q", c[0], got, c[3])
		}
	}
	if !strings.HasPrefix(order, "12") || !strings.HasSuffix(order, "1") {
		t.Error(order)
	}
	part, err := g.Receiver() // only what is below the group
	if got := send(part, "version", "", ""); err != nil || !strings.Contains(got, "nothing is connected") {
		t.Error(got, err)
	}
	spec, err := app.TopicSpec()
	if err != nil || !strings.Contains(string(spec), `"events.add"`) || !strings.Contains(string(spec), `"required":["text"]`) {
		t.Error(string(spec), err)
	}

	bad := gowuwu.NewApp[TopicApp]()
	bad.Add(version).Topic("same")
	bad.Add(hello).Topic("same")
	err = bad.Build()
	t.Log(err)
	if err == nil || !strings.Contains(err.Error(), "already used") {
		t.Error(err)
	}
	noBroker := gowuwu.NewApp[TopicApp]()
	noBroker.Add(version).Topic("v")
	t.Log(noBroker.Exec(t.Context()))
}
