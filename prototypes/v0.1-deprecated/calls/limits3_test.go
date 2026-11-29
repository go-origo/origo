package calls

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"example.com/auth"
	"github.com/gowuwu/gowuwu"
)

// A handler's background job runs after the reply, as the same user. Another app is mounted
// inside this one, and its own handlers and commands work.
func TestSkAllowed(t *testing.T) {
	app, inner := newApp(), newApp()
	who := func(c *Ctx[none]) (string, error) { return c.Ext().MustUser().Name, nil }
	app.Add(who).Name("who").SignedIn()
	inner.Add(who).Name("who").Get("/inner/who").SignedIn()
	inner.Handle("GET /inner/raw", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		a, e1 := inner.Call(r.Context(), who, nil)
		b, e2 := app.Call(r.Context(), who, nil)
		fmt.Fprint(w, a, "|", e1, "|", b, "|", e2)
	}))
	ih, err := inner.Handler()
	if err != nil {
		t.Fatal(err)
	}
	const n = 50
	jobs := make(chan string, n)
	app.Handle("/inner/", ih).SignedIn()
	app.Handle("GET /job", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := context.WithoutCancel(r.Context())
		go func() {
			time.Sleep(5 * time.Millisecond)
			got, err := app.Call(ctx, who, nil)
			jobs <- fmt.Sprint(got, "|", err, "|", r.Context().Err())
		}()
	})).SignedIn()
	h, err := app.Handler()
	if err != nil {
		t.Fatal(err)
	}
	s := httptest.NewServer(h)
	defer s.Close()
	ask := func(path, user string) string {
		r, _ := http.NewRequest("GET", s.URL+path, nil)
		r.Header.Set("Authorization", user)
		res, err := http.DefaultClient.Do(r)
		if err != nil {
			return err.Error()
		}
		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)
		return string(b)
	}
	if got := ask("/inner/who", "ada"); got != `"ada"` {
		t.Error(got)
	}
	if got := ask("/inner/raw", "ada"); got != "ada|<nil>|ada|<nil>" {
		t.Error(got)
	}
	want := map[string]bool{}
	for i := range n {
		user := fmt.Sprint("u", i)
		ask("/job", user)
		want[user+"|<nil>|context canceled"] = true
	}
	for range n {
		if got := <-jobs; !want[got] {
			t.Error(got)
		}
	}
}

// A Wrap that runs next in another goroutine, and returns before it has ended.
func TestSkWrapLeavesEarly(t *testing.T) {
	app, ended := newApp(), make(chan error, 1)
	app.Wrap(func(c *gowuwu.Call, next gowuwu.Next) error {
		done := make(chan error, 1)
		go func() { done <- next(c) }()
		select {
		case err := <-done:
			return err
		case <-time.After(5 * time.Millisecond):
			go func() { ended <- <-done }()
			return fmt.Errorf("too slow")
		}
	})
	slow := func(c *Ctx[none]) (string, error) {
		time.Sleep(30 * time.Millisecond)
		return c.Ext().MustUser().Name, nil
	}
	fast := func(c *Ctx[none]) (string, error) { return c.Ext().MustUser().Name, nil }
	app.Add(slow).Name("slow")
	app.Add(fast).Name("fast")
	build(t, app)
	_, err := app.Call(t.Context(), slow, nil)
	has(t, err, "too slow")
	if err := <-ended; err != auth.ErrSignIn {
		t.Error(err)
	}
	if _, err := app.Call(t.Context(), fast, nil); err != auth.ErrSignIn {
		t.Error(err)
	}
}

// LIMIT: a command that ignores c goes on after a goroutine was stopped.
func TestSkIgnoresC(t *testing.T) {
	app, did := newApp(), ""
	cmd := func(c *Ctx[none]) (string, error) {
		var name string
		done := make(chan struct{})
		go func() { defer close(done); name = c.Ext().MustUser().Name }()
		<-done
		did = fmt.Sprintf("inserted by %q", name) // without c
		return did, nil
	}
	app.Add(cmd).Name("cmd")
	build(t, app)
	got, err := app.Call(t.Context(), cmd, nil)
	t.Logf("LIMIT: %q %v, but %s", got, err, did)
}
