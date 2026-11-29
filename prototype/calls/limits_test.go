package calls

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"example.com/auth"
	"example.com/lang"
	"github.com/gowuwu/gowuwu"
)

// A signed-in user's handler calls a protected command.
func TestSkHandlerUser(t *testing.T) {
	app := newApp()
	who := func(c *Ctx[none]) (string, error) {
		return c.Ext().MustUser().Name + " " + c.Ext().Lang() + " " + c.Channel(), nil
	}
	app.Add(who).Name("who").SignedIn()
	app.Handle("GET /page", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got, err := app.Call(r.Context(), who, nil)
		fmt.Fprint(w, auth.MustUser(r.Context()).Name, "|", lang.Of(r.Context()), "|", got, "|", err)
	})).SignedIn()
	h, err := app.Handler()
	if err != nil {
		t.Fatal(err)
	}
	code, body := get(h, "GET", "/page", "", "Authorization", "ada", "Accept-Language", "fr")
	t.Log(code, body)
	if body != "ada|fr|ada fr |<nil>" {
		t.Error(body)
	}
}

// A worker that gets a command's context: does the answer depend on timing?
func TestSkWorkerTiming(t *testing.T) {
	for _, slow := range []bool{false, true} {
		app := newApp()
		jobs, results := make(chan context.Context, 1), make(chan error, 1)
		send := func(*gowuwu.Ctx[none]) (string, error) { return "sent", nil }
		ended := make(chan struct{})
		enqueue := func(c *gowuwu.Ctx[none]) (string, error) {
			jobs <- context.WithoutCancel(c)
			if slow {
				time.Sleep(50 * time.Millisecond)
			}
			return "queued", nil
		}
		app.Add(send).Name("send")
		app.Add(enqueue).Name("enqueue")
		build(t, app)
		go func() {
			ctx := <-jobs
			if !slow {
				<-ended
			}
			_, err := app.Call(ctx, send, nil)
			results <- err
		}()
		_, _ = app.Call(t.Context(), enqueue, nil)
		close(ended)
		err := <-results
		t.Logf("the command is still running: %v -> %v", slow, err)
		if err == nil {
			t.Error("the answer depends on timing")
		}
	}
}

// A Must in a goroutine fails. What does the rest of the command do?
func TestSkGoroutineGoesOn(t *testing.T) {
	app := newApp()
	var did []string
	cmd := func(c *Ctx[none]) (string, error) {
		var u auth.User
		var wg sync.WaitGroup
		wg.Go(func() { u = c.Ext().MustUser() })
		wg.Wait()
		if err := c.Err(); err != nil { // what a database call with c does first
			return "", err
		}
		did = append(did, fmt.Sprintf("inserted by %q", u.Name))
		return "ok", nil
	}
	app.Add(cmd).Name("cmd")
	build(t, app)
	got, err := app.Call(t.Context(), cmd, nil)
	t.Logf("%q %v side effects: %v", got, err, did)
	if did != nil || err != auth.ErrSignIn {
		t.Error("it went on without a user")
	}
}

func TestSkWaitsForGoroutine(t *testing.T) {
	app := newApp()
	cmd := func(c *Ctx[none]) (string, error) {
		users := make(chan auth.User)
		go func() { users <- c.Ext().MustUser() }()
		select {
		case u := <-users:
			return u.Name, nil
		case <-c.Done():
			return "", c.Err()
		case <-time.After(300 * time.Millisecond):
			return "waited", nil
		}
	}
	app.Add(cmd).Name("cmd")
	build(t, app)
	start := time.Now()
	_, err := app.Call(t.Context(), cmd, nil)
	if took := time.Since(start); took > 200*time.Millisecond || err != auth.ErrSignIn {
		t.Error("waited", took.Round(10*time.Millisecond), err)
	}
}

// recover() that panics again with something else, with and without a Wrap.
func TestSkRepanic(t *testing.T) {
	for wraps := range 3 {
		app := newApp()
		for range wraps {
			app.Wrap(func(c *gowuwu.Call, next gowuwu.Next) error {
				err := next(c)
				t.Logf("%d wraps: a Wrap sees %.60q", wraps, fmt.Sprint(err))
				return err
			})
		}
		cmd := func(c *Ctx[none]) (string, error) {
			defer func() {
				if r := recover(); r != nil {
					panic(fmt.Errorf("rolled back: %v", r))
				}
			}()
			return c.Ext().MustUser().Name, nil
		}
		app.Add(cmd).Name("cmd").Get("/cmd")
		h, err := app.Handler()
		if err != nil {
			t.Fatal(err)
		}
		code, body := get(h, "GET", "/cmd", "")
		t.Log(wraps, "wraps:", code, body)
		if code != 401 {
			t.Error(wraps, "wraps:", code)
		}
	}
}

// A hidden stop followed by a panic must not spoil the next attempt.
func TestSkStaleMark(t *testing.T) {
	app, tries := newApp(), 0
	app.Wrap(func(c *gowuwu.Call, next gowuwu.Next) error {
		if err := next(c); err != nil {
			return next(auth.WithUser(c, auth.User{Name: "guest"}))
		}
		return nil
	})
	cmd := func(c *Ctx[none]) (string, error) {
		if tries++; tries == 1 {
			func() {
				defer func() { recover() }()
				c.Ext().MustUser()
			}()
			panic("another bug")
		}
		return "saved by " + c.Ext().MustUser().Name, nil
	}
	app.Add(cmd).Name("cmd")
	build(t, app)
	got, err := app.Call(t.Context(), cmd, nil)
	t.Logf("%q %v", got, err)
	if got != "saved by guest" || err != nil {
		t.Error("the second attempt was correct")
	}
}

// A Must used later by something that a value returned.
func TestSkLazyMust(t *testing.T) {
	lazy := gowuwu.NewValue(func(c *gowuwu.Call) (func() string, error) {
		return func() string { return auth.MustUser(c).Name }, nil
	})
	app := newApp()
	hidden := func(c *Ctx[none]) (out string, err error) {
		name := lazy.Must(c)
		func() {
			defer func() { recover() }()
			out = name()
		}()
		return "ran without a user", nil
	}
	goroutine := func(c *Ctx[none]) (out string, err error) {
		name := lazy.Must(c)
		var wg sync.WaitGroup
		wg.Go(func() { out = name() })
		wg.Wait()
		return "ran without a user", nil
	}
	app.Add(hidden).Name("hidden")
	app.Add(goroutine).Name("goroutine")
	build(t, app)
	for name, f := range map[string]func(*Ctx[none]) (string, error){"hidden": hidden, "goroutine": goroutine} {
		got, err := app.Call(t.Context(), f, nil)
		t.Logf("%s: %q %v", name, got, err)
		if err != auth.ErrSignIn {
			t.Error(name, "succeeded")
		}
	}
}

// A deferred Must while the command is panicking.
func TestSkMustWhilePanicking(t *testing.T) {
	log := logs(t)
	app := newApp()
	cmd := func(c *Ctx[none]) (string, error) {
		defer func() { c.Ext().MustUser() }()
		panic("disk is corrupted")
	}
	app.Add(cmd).Name("cmd").Get("/cmd")
	h, err := app.Handler()
	if err != nil {
		t.Fatal(err)
	}
	code, body := get(h, "GET", "/cmd", "")
	t.Logf("%d %s log=%q", code, body, log)
	if !strings.Contains(log.String(), "during a panic") && !strings.Contains(log.String(), "corrupted") {
		t.Error("nothing tells that the command was panicking")
	}
}

// A stream's cleanup panics after the caller's break.
func TestSkBreakThenPanic(t *testing.T) {
	log := logs(t)
	app := gowuwu.New()
	stream := func(c *gowuwu.Ctx[none]) (gowuwu.Stream[int], error) {
		return func(yield func(int, error) bool) {
			if !yield(1, nil) {
				panic("cleanup failed")
			}
		}, nil
	}
	app.Add(stream).Name("stream")
	build(t, app)
	items, _ := app.Call(t.Context(), stream, nil)
	for range items {
		break
	}
	t.Logf("log=%.150q", log)
	if !strings.Contains(log.String(), "cleanup failed") {
		t.Error("the panic is lost")
	}
}

func TestSkNilContext(t *testing.T) {
	app := newApp()
	f := func(*gowuwu.Ctx[none]) (int, error) { return 1, nil }
	app.Add(f).Name("f")
	build(t, app)
	defer func() {
		if r := recover(); r != nil {
			t.Error("panic:", r)
		}
	}()
	var ctx context.Context
	t.Log(app.Call(ctx, f, nil))
}

// An output that can't be encoded, with a private error.
type leaky struct{}

func (leaky) MarshalJSON() ([]byte, error) { return nil, errors.New("db at 10.0.0.1 is down") }

type bomb struct{}

func (bomb) MarshalJSON() ([]byte, error) { panic("secret bomb") }

func TestSkOutputErrors(t *testing.T) {
	log := logs(t)
	app := newApp()
	app.Add(func(*gowuwu.Ctx[none]) (leaky, error) { return leaky{}, nil }).Name("leaky").Get("/leaky").MCP()
	app.Add(func(*gowuwu.Ctx[none]) (bomb, error) { return bomb{}, nil }).Name("bomb").Get("/bomb").MCP()
	app.Handle("POST /mcp", app.MCPHandler())
	h, err := app.Handler()
	if err != nil {
		t.Fatal(err)
	}
	try := func(m, p, body string) (out string) {
		defer func() {
			if r := recover(); r != nil {
				out = fmt.Sprintf("PANIC %.40v", r)
			}
		}()
		log.Reset()
		code, got := get(h, m, p, body)
		return fmt.Sprint(code, " ", got)
	}
	for _, name := range []string{"leaky", "bomb"} {
		mcp := try("POST", "/mcp", `{"id":1,"method":"tools/call","params":{"name":"`+name+`"}}`)
		t.Logf("%s mcp  %s\n  log=%.100q", name, mcp, log)
		web := try("GET", "/"+name, "")
		t.Logf("%s http %s\n  log=%.100q", name, web, log)
		if strings.Contains(mcp, "10.0.0.1") || strings.Contains(mcp+web, "PANIC") || log.Len() == 0 {
			t.Error(name, mcp, web)
		}
	}
}

// A channel without a name looks like trusted Go code.
func TestSkEmptyChannel(t *testing.T) {
	app := gowuwu.New()
	app.Wrap(func(c *gowuwu.Call, next gowuwu.Next) error {
		if c.Channel() == "" {
			return next(c) // started by our own code
		}
		return auth.ErrSignIn
	})
	app.Each(func(cmd *gowuwu.Command) error { cmd.Expose("", cmd.Name); return nil })
	app.Add(func(*gowuwu.Ctx[none]) (string, error) { return "secret", nil }).Name("secret")
	err := app.Build()
	if err == nil {
		err = app.Commands()[0].Run(t.Context(), gowuwu.Request{}, func(v any) error { t.Error("got", v); return nil })
	}
	t.Log(err)
}

// A handler with its own recoverer, as most routers have.
func TestSkRecoverer(t *testing.T) {
	app := newApp()
	app.Handle("GET /x", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if v := recover(); v != nil && v != http.ErrAbortHandler {
				http.Error(w, "recovered", 500)
			}
		}()
		auth.MustUser(r.Context())
	}))
	h, err := app.Handler()
	if err != nil {
		t.Fatal(err)
	}
	s := httptest.NewServer(h)
	defer s.Close()
	res, err := http.Get(s.URL + "/x")
	if err != nil {
		t.Log("LIMIT:", err)
		return
	}
	defer res.Body.Close()
	t.Log("LIMIT:", res.StatusCode)
}

// A goroutine stopped by attempt one, while attempt two runs.
func TestSkLateStopSpoilsRetry(t *testing.T) {
	app, tries := newApp(), 0
	stopped, second := make(chan struct{}), make(chan struct{})
	app.Wrap(func(c *gowuwu.Call, next gowuwu.Next) error {
		if err := next(c); err == nil || err == auth.ErrSignIn {
			return err
		}
		return next(auth.WithUser(c, auth.User{Name: "guest"}))
	})
	cmd := func(c *Ctx[none]) (string, error) {
		if tries++; tries == 1 {
			go func() { defer close(stopped); <-second; c.Ext().MustUser() }()
			return "", errors.New("flaky")
		}
		close(second)
		<-stopped
		return c.Ext().MustUser().Name, nil
	}
	app.Add(cmd).Name("cmd")
	build(t, app)
	got, err := app.Call(t.Context(), cmd, nil)
	t.Logf("%q %v", got, err)
}

// Goexit in the main goroutine, from a kept context.
func TestSkKeptMust(t *testing.T) {
	if os.Getenv("CHILD") == "" {
		out, err := child(t)
		i := max(strings.Index(out, "fatal"), 0)
		t.Logf("%v\n%.400s", err, out[i:])
		return
	}
	app := newApp()
	var kept *Ctx[none]
	cmd := func(c *Ctx[none]) (string, error) { kept = c; return "", nil }
	app.Add(cmd).Name("cmd")
	build(t, app)
	_, _ = app.Call(t.Context(), cmd, nil)
	defer func() { t.Log("recovered", recover()) }()
	kept.Ext().MustUser()
	t.Error("went on")
}
