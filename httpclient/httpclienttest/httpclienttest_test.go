package httpclienttest_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/httpclient"
	"github.com/go-origo/origo/httpclient/httpclienttest"
	origotest "github.com/go-origo/origo/testing"
	"github.com/go-origo/origo/web"
)

// inApp runs fn in a command of an app with a fake.
func inApp(t *testing.T, fake func(*httpclienttest.Fake), fn func(ctx context.Context)) *httpclienttest.Fake {
	t.Helper()
	opts, f := httpclienttest.Isolate(origo.Options[core.App]{
		Env:    origo.NewEnv(nil),
		Config: origo.Config{Channels: []core.Channel{web.New(web.Config{})}},
		Register: func(a *core.App) {
			a.HTTP("GET /").Command(func(ctx context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
				fn(ctx)
				return core.NoOutput{}, nil
			})
		},
	})
	fake(f)
	origotest.New(t, opts).HTTP("GET /").OK()
	return f
}

func TestPatterns(t *testing.T) {
	for _, tt := range []struct {
		pattern, method, url string
		want                 bool
	}{
		{"api.github.com/repos/*", "GET", "https://api.github.com/repos/acme/shop", true},
		{"github.com/*", "GET", "https://api.github.com/user", true},
		{"GET api.github.com/*", "GET", "https://api.github.com/user", true},
		{"POST api.github.com/*", "GET", "https://api.github.com/user", false},
		{"https://api.github.com/user", "GET", "https://api.github.com/user/", true},
		{"example.com/users", "GET", "https://example.com/users?page=2", false},
		{"example.com/users?page=*", "GET", "https://example.com/users?page=2", true},
		{"example.com/*/items/*", "GET", "https://example.com/a/b/items/c", true},
		{"example.com/*/items", "GET", "https://example.com/a/items/c", false},
		{"customers/vip@example.com", "GET", "https://h/customers/vip%40example.com", true},
		{"*", "GET", "https://h", true},
		{"", "GET", "https://h", true},
		{"a.c/*", "GET", "https://abc/", false},
	} {
		var err error
		inApp(t, func(f *httpclienttest.Fake) { f.Respond(tt.pattern, httpclienttest.Status(200)) }, func(ctx context.Context) {
			_, err = httpclient.Send(ctx, tt.method, tt.url)
		})
		if (err == nil) != tt.want || err != nil && !errors.Is(err, httpclient.ErrNotFaked) {
			t.Errorf("%q and %s %s: got %v, want %v", tt.pattern, tt.method, tt.url, err, tt.want)
		}
	}
}

func TestUnmatchedRequestsFail(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(204) }))
	defer srv.Close()
	f := inApp(t, func(f *httpclienttest.Fake) {
		f.Respond("example.com/*", httpclienttest.Status(200)).AllowStrayRequests("GET " + srv.URL + "/*")
	}, func(ctx context.Context) {
		_, err := httpclient.Retry(3).Get(ctx, "https://u:secret@other.example/x?k=secret")
		if !errors.Is(err, httpclient.ErrNotFaked) || !strings.Contains(err.Error(), "GET https://other.example/x with a query string") || strings.Contains(err.Error(), "secret") {
			t.Errorf("got %v", err)
		}
		if res, err := httpclient.Get(ctx, srv.URL+"/x"); err != nil || res.Status != 204 {
			t.Errorf("got %+v, %v", res, err)
		}
		if _, err := httpclient.Post(ctx, srv.URL+"/x"); !errors.Is(err, httpclient.ErrNotFaked) {
			t.Errorf("got %v", err)
		}
	})
	httpclienttest.AssertSentCount(t, f, 1)
}

func TestSequencesAnswerWithoutWaits(t *testing.T) {
	var got []string
	started := time.Now()
	f := inApp(t, func(f *httpclienttest.Fake) {
		f.Respond("a.example/*", httpclienttest.NewSequence(
			httpclienttest.FailedConnection(), httpclienttest.Status(503).WithHeader("Retry-After", "20"), httpclienttest.JSON(200, "ok"),
		)).Respond("b.example/*", httpclienttest.NewSequence().WhenEmpty(httpclienttest.Status(500)))
	}, func(ctx context.Context) {
		s, err := httpclient.Retry(3, time.Hour).GetJSON[string](ctx, "https://a.example/x")
		got = append(got, s, fmt.Sprint(err))
		if _, err := httpclient.Get(ctx, "https://a.example/x"); !errors.Is(err, httpclient.ErrNotFaked) {
			t.Errorf("got %v", err)
		}
		// Waits are skipped, but count: attempts at 0, 2 and 4 seconds.
		_, err = httpclient.Retry(9, 2*time.Second).TotalTimeout(5*time.Second).Get(ctx, "https://b.example/x")
		got = append(got, fmt.Sprint(err))
	})
	want := "ok|<nil>|httpclient: GET https://b.example/x returned 500 Internal Server Error"
	if strings.Join(got, "|") != want {
		t.Errorf("got %q, want %q", got, want)
	}
	httpclienttest.AssertSentCount(t, f, 3+1+3)
	if took := time.Since(started); took > 30*time.Second {
		t.Errorf("the retries waited: %v", took)
	}
}

func TestRequestsShowWhatWasSent(t *testing.T) {
	f := inApp(t, func(f *httpclienttest.Fake) {
		f.Respond("*", httpclienttest.AnswerFunc(func(req *httpclienttest.Request) httpclienttest.Answer {
			if req.HasHeader("Authorization", "Bearer good") {
				return httpclienttest.Status(200).WithBody([]byte("hello"))
			}
			return httpclienttest.Status(401)
		}))
	}, func(ctx context.Context) {
		res, err := httpclient.Token("good").JSON(map[string]string{"name": "Ada"}).Post(ctx, "https://h/users")
		if err != nil || res.Text() != "hello" {
			t.Errorf("got %+v, %v", res, err)
		}
		if res, err := httpclient.Form(url.Values{"q": {"1"}}).Put(ctx, "https://h/form"); err != nil || res.Status != 401 {
			t.Errorf("got %+v, %v", res, err)
		}
		if _, err := httpclient.Form(url.Values{"q": {"2"}}).Attach("doc", httpclient.AttachData([]byte("x"), "a.txt")).Post(ctx, "https://h/files"); err != nil {
			t.Error(err)
		}
	})
	httpclienttest.AssertSent(t, f, func(req *httpclienttest.Request) bool {
		body, err := req.JSON[map[string]string]()
		return req.Method == "POST" && req.URL == "https://h/users" && err == nil && body["name"] == "Ada" && req.Data()["name"] == "Ada"
	})
	httpclienttest.AssertSent(t, f, func(req *httpclienttest.Request) bool {
		return req.Method == "PUT" && req.Data()["q"] == "1"
	})
	httpclienttest.AssertSent(t, f, func(req *httpclienttest.Request) bool {
		return req.HasFile("doc", "a.txt") && string(req.Files[0].Contents) == "x" && req.Data()["q"] == "2"
	})
	httpclienttest.AssertNotSent(t, f, func(req *httpclienttest.Request) bool { return req.Method == "DELETE" })
}

func TestBodyReplacedByAHookIsRecorded(t *testing.T) {
	f := inApp(t, func(f *httpclienttest.Fake) { f.Respond("*", httpclienttest.Status(200)) }, func(ctx context.Context) {
		c := httpclient.BeforeSending(func(req *http.Request) error {
			req.Body = io.NopCloser(strings.NewReader("replaced"))
			return nil
		})
		for _, c := range []*httpclient.Client{c, c.JSON("first")} {
			if _, err := c.Post(ctx, "https://h/x"); err != nil {
				t.Error(err)
			}
		}
	})
	httpclienttest.AssertSentCount(t, f, 2)
	httpclienttest.AssertNotSent(t, f, func(req *httpclienttest.Request) bool { return string(req.Body) != "replaced" })
}

type failures struct {
	testing.TB
	messages []string
}

func (f *failures) Helper() {}
func (f *failures) Fatalf(format string, args ...any) {
	f.messages = append(f.messages, fmt.Sprintf(format, args...))
}

func TestFailedAssertionsListTheRequests(t *testing.T) {
	f := inApp(t, func(f *httpclienttest.Fake) { f.Respond("*", httpclienttest.Status(200)) }, func(ctx context.Context) {
		if _, err := httpclient.Get(ctx, "https://h/x"); err != nil {
			t.Error(err)
		}
	})
	rec := &failures{TB: t}
	httpclienttest.AssertSent(rec, f, func(*httpclienttest.Request) bool { return false })
	httpclienttest.AssertNotSent(rec, f, func(*httpclienttest.Request) bool { return true })
	httpclienttest.AssertSentCount(rec, f, 2)
	httpclienttest.AssertNothingSent(rec, f)
	if len(rec.messages) != 4 {
		t.Fatalf("got %q", rec.messages)
	}
	for _, m := range rec.messages {
		if !strings.Contains(m, "  GET https://h/x\n") {
			t.Errorf("got %q", m)
		}
	}
}
