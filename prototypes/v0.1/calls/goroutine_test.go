package calls

import (
	"context"
	"iter"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	"example.com/auth"
	"github.com/gowuwu/gowuwu"
)

// child runs this test again in another process, and returns its output.
func child(t *testing.T) (out string, err error) {
	cmd := exec.Command(os.Args[0], "-test.run=^"+t.Name()+"$", "-test.v")
	cmd.Env = append(os.Environ(), "CHILD=1")
	b, err := cmd.CombinedOutput()
	return string(b), err
}

// A handler's goroutine reads a stream, and the body of its loop calls a Must method.
func TestMustInLoopInGoroutine(t *testing.T) {
	if os.Getenv("CHILD") == "" {
		if out, err := child(t); err != nil {
			t.Fatalf("%v\n%.600s", err, out)
		}
		return
	}
	app := newApp()
	app.Add(streamed).Name("streamed")
	app.Handle("GET /x", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var wg sync.WaitGroup
		wg.Go(func() {
			items, _ := app.Call(r.Context(), streamed, nil)
			for range items {
				auth.MustUser(r.Context())
			}
		})
		wg.Wait()
	}))
	h, err := app.Handler()
	if err != nil {
		t.Fatal(err)
	}
	if code, body := get(h, "GET", "/x", ""); code != 401 {
		t.Error(code, body)
	}
	// The same loop, in the handler's own goroutine.
	own := newApp()
	own.Add(streamed).Name("streamed")
	own.Handle("GET /x", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		items, _ := own.Call(r.Context(), streamed, nil)
		for range items {
			auth.MustUser(r.Context())
		}
	}))
	h, err = own.Handler()
	if err != nil {
		t.Fatal(err)
	}
	if code, body := get(h, "GET", "/x", ""); code != 401 {
		t.Error(code, body)
	}
}

// LIMIT: a command that waits for a value which the stopped goroutine never sends has to
// watch c.Done() too. Then it returns the Must error.
func TestMustGoroutineNeverSends(t *testing.T) {
	app := newApp()
	cmd := func(c *Ctx[none]) (string, error) {
		users := make(chan auth.User)
		go func() { users <- c.Ext().MustUser() }()
		select {
		case u := <-users:
			return u.Name, nil
		case <-c.Done():
			return "", c.Err()
		}
	}
	app.Add(cmd).Name("cmd")
	build(t, app)
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := app.Call(ctx, cmd, nil)
	t.Log("waited until the deadline:", time.Since(start).Round(10*time.Millisecond), err)
	if err != auth.ErrSignIn {
		t.Error(err)
	}
}

// LIMIT: this crashes the process. Another goroutine uses iter.Pull on an iterator that stops.
func TestMustPullInGoroutine(t *testing.T) {
	if os.Getenv("CHILD") == "" {
		out, err := child(t)
		i := max(strings.Index(out, "panic: "), 0)
		t.Logf("LIMIT: %v\n%.200s", err, out[i:])
		return
	}
	app := newApp()
	cmd := func(c *Ctx[none]) (string, error) {
		var wg sync.WaitGroup
		wg.Go(func() {
			next, stop := iter.Pull(func(yield func(string) bool) { yield(c.Ext().MustUser().Name) })
			defer stop()
			next()
		})
		wg.Wait()
		return "", nil
	}
	app.Add(cmd).Name("cmd")
	build(t, app)
	t.Log(app.Call(t.Context(), cmd, nil))
}

// A recover in the command's own code can't hide a stop, and a handled one leaves nothing behind.
func TestMustRecovered(t *testing.T) {
	app := newApp()
	cmd := func(c *Ctx[none]) (out string, err error) {
		defer func() { recover() }()
		return c.Ext().MustUser().Name, nil
	}
	app.Add(cmd).Name("cmd")
	build(t, app)
	v := gowuwu.NewValue(func(c *gowuwu.Call) (string, error) {
		defer func() { recover() }()
		return auth.MustUser(c).Name, nil
	})
	value := func(c *Ctx[none]) (string, error) {
		_, err := v.Get(c)
		outer := gowuwu.NewValue(func(*gowuwu.Call) (string, error) { return c.Ext().MustUser().Name, nil })
		_, err2 := outer.Get(c) // it uses the command's c, not its own
		if err != auth.ErrSignIn || err2 != auth.ErrSignIn {
			t.Error(err, err2)
		}
		return "went on", nil
	}
	retry := newApp()
	tries := 0
	retry.Wrap(func(c *gowuwu.Call, next gowuwu.Next) error {
		if err := next(c); err != auth.ErrSignIn {
			t.Error(err)
		}
		return next(auth.WithUser(c, auth.User{Name: "guest"}))
	})
	again := func(c *Ctx[none]) (string, error) { tries++; return c.Ext().MustUser().Name, nil }
	retry.Add(again).Name("again")
	build(t, retry)
	if got, err := retry.Call(t.Context(), again, nil); got != "guest" || err != nil || tries != 2 {
		t.Error(got, err, tries)
	}
	plain := newApp()
	plain.Add(value).Name("value")
	build(t, plain)
	if got, err := plain.Call(t.Context(), value, nil); got != "went on" || err != nil {
		t.Error(got, err)
	}
	if got, err := app.Call(t.Context(), cmd, nil); got != "" || err != auth.ErrSignIn {
		t.Error(got, err)
	}
}

// With more than 100 commands running, each start also looks at its own stack.
func BenchmarkCallWhileBusy(b *testing.B) {
	app, p := benchApp(b, 0)
	stop := make(chan struct{})
	busy := gowuwu.New()
	wait := func(c *gowuwu.Ctx[none]) (int, error) { <-stop; return 1, nil }
	busy.Add(wait).Name("wait")
	build(b, busy)
	var wg sync.WaitGroup
	for range 200 {
		wg.Go(func() { _, _ = busy.Call(context.Background(), wait, nil) })
	}
	time.Sleep(50 * time.Millisecond)
	for b.Loop() {
		if _, err := app.Call(b.Context(), p.Sum, pair{1, 2}); err != nil {
			b.Fatal(err)
		}
	}
	close(stop)
	wg.Wait()
}

// LIMIT: context.Background() in a new goroutine each time hides everything. This stops by
// itself after 3000 levels. A real one would end only when the memory does.
func TestRecursionInGoroutines(t *testing.T) {
	app, levels := newApp(), 0
	var cmd func(c *Ctx[none]) (string, error)
	cmd = func(c *Ctx[none]) (out string, err error) {
		if levels++; levels == 3000 {
			return "never stopped", nil
		}
		var wg sync.WaitGroup
		wg.Go(func() { out, err = app.Call(context.Background(), cmd, nil) })
		wg.Wait()
		return
	}
	app.Add(cmd).Name("cmd")
	build(t, app)
	got, err := app.Call(t.Context(), cmd, nil)
	t.Log("LIMIT:", levels, got, err)
}
