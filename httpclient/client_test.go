package httpclient_test

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/cli"
	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/httpclient"
)

// inApp runs fn with the ctx of a command of an app.
func inApp(t *testing.T, configure func(*httpclient.Config), fn func(ctx context.Context)) {
	t.Helper()
	var run *core.Command[core.NoInput, core.NoOutput]
	app, err := origo.New(origo.Options[core.App]{
		Env:    origo.NewEnv(nil),
		Config: origo.Config{Channels: []core.Channel{cli.New(cli.Config{})}},
		Configure: func(cfg *origo.Config, _ *origo.Env) {
			if configure != nil {
				configure(origo.Section[httpclient.Config](cfg))
			}
		},
		Register: func(a *core.App) {
			run = a.CLI("run").Command(func(ctx context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
				fn(ctx)
				return core.NoOutput{}, nil
			})
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := app.Close(context.Background()); err != nil {
			t.Error(err)
		}
	}()
	if _, err := run.Call(t.Context(), core.NoInput{}); err != nil {
		t.Error(err)
	}
}

type echoed struct {
	Method string
	URL    string
	Header http.Header
	Body   string
}

// echo answers each request with what it got.
func echo(t *testing.T) *httptest.Server {
	return serve(t, func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		_ = json.MarshalWrite(w, echoed{r.Method, r.URL.String(), r.Header, string(body)})
	})
}

func serve(t *testing.T, h http.HandlerFunc) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return srv
}

func echoOf(ctx context.Context, t *testing.T, c *httpclient.Client, method, url string) echoed {
	t.Helper()
	res, err := c.Send(ctx, method, url)
	if err != nil {
		t.Fatal(err)
	}
	got, err := res.JSON[echoed]()
	if err != nil {
		t.Fatal(err)
	}
	return got
}

type roundTripper func(*http.Request) (*http.Response, error)

func (f roundTripper) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func answer(status int, header http.Header, body string) *http.Response {
	return &http.Response{StatusCode: status, Header: header, Body: io.NopCloser(strings.NewReader(body))}
}

func TestRequestsCarryTheirOptions(t *testing.T) {
	srv := echo(t)
	inApp(t, nil, func(ctx context.Context) {
		got := echoOf(ctx, t, httpclient.BaseURL(srv.URL+"/v1?key=k").
			URLParameters(map[string]string{"owner": "a/../b", "id": "1 2"}).
			Query(url.Values{"tag": {"x", "y"}}).QueryParam("page", "2").
			Headers(map[string]string{"X-One": "1"}).Header("X-Two", "2").
			AcceptJSON().Token("t0ken").UserAgent("test/1").
			JSON(map[string]time.Duration{"wait": time.Minute}), "POST", "/u/{owner}/{id}?q=1")
		if got.Method != "POST" || got.URL != "/v1/u/a%2F..%2Fb/1%202?key=k&q=1&page=2&tag=x&tag=y" || got.Body != `{"wait":"1m0s"}` {
			t.Errorf("got %+v", got)
		}
		for name, want := range map[string]string{
			"X-One": "1", "X-Two": "2", "Accept": "application/json", "Authorization": "Bearer t0ken",
			"User-Agent": "test/1", "Content-Type": "application/json",
		} {
			if got.Header.Get(name) != want {
				t.Errorf("%s = %q, want %q", name, got.Header.Get(name), want)
			}
		}

		got = echoOf(ctx, t, httpclient.BasicAuth("ada", "pw").Accept("text/csv").Form(url.Values{"a": {"1"}}), "PUT", srv.URL)
		if got.Body != "a=1" || got.Header.Get("Authorization") != "Basic YWRhOnB3" || got.Header.Get("User-Agent") != "origo" ||
			got.Header.Get("Accept") != "text/csv" || got.Header.Get("Content-Type") != "application/x-www-form-urlencoded" {
			t.Errorf("got %+v", got)
		}
	})
}

func TestVerbs(t *testing.T) {
	srv := echo(t)
	inApp(t, nil, func(ctx context.Context) {
		for method, send := range map[string]func(context.Context, string) (*httpclient.Response, error){
			"GET": httpclient.Get, "POST": httpclient.Post, "PUT": httpclient.Put, "PATCH": httpclient.Patch, "DELETE": httpclient.Delete,
		} {
			res, err := send(ctx, srv.URL)
			if err != nil {
				t.Fatal(err)
			}
			if got, err := res.JSON[echoed](); err != nil || got.Method != method {
				t.Errorf("%s: got %+v, %v", method, got, err)
			}
		}
		for method, send := range map[string]func(context.Context, string) (echoed, error){
			"GET": httpclient.GetJSON[echoed], "POST": httpclient.PostJSON[echoed], "PUT": httpclient.PutJSON[echoed],
			"PATCH": httpclient.PatchJSON[echoed], "DELETE": httpclient.DeleteJSON[echoed],
		} {
			if got, err := send(ctx, srv.URL); err != nil || got.Method != method {
				t.Errorf("%s: got %+v, %v", method, got, err)
			}
		}
		if res, err := httpclient.Head(ctx, srv.URL); err != nil || res.Status != 200 || len(res.Body) != 0 {
			t.Errorf("HEAD: got %+v, %v", res, err)
		}
		res, err := httpclient.Send(ctx, "OPTIONS", srv.URL)
		if err != nil || !strings.Contains(res.Text(), "OPTIONS") {
			t.Errorf("OPTIONS: %v", err)
		}
	})
}

func TestClientsAreImmutable(t *testing.T) {
	srv := echo(t)
	inApp(t, nil, func(ctx context.Context) {
		base := httpclient.BaseURL(srv.URL).Header("X-A", "a")
		var wg sync.WaitGroup
		for i := range 20 {
			wg.Go(func() {
				id := fmt.Sprint(i)
				got := echoOf(ctx, t, base.Header("X-B", id).QueryParam("id", id), "GET", "/")
				if got.Header.Get("X-B") != id || got.URL != "/?id="+id {
					t.Errorf("request %d: got %+v", i, got)
				}
			})
		}
		wg.Wait()
		if got := echoOf(ctx, t, base, "GET", "/"); got.Header.Get("X-B") != "" || got.URL != "/" {
			t.Errorf("the base client changed: %+v", got)
		}
	})
}

func TestNamedClients(t *testing.T) {
	srv := echo(t)
	inApp(t, func(cfg *httpclient.Config) {
		cfg.UserAgent = "acme/1"
		cfg.Clients = map[string]*httpclient.Client{"api": httpclient.BaseURL(srv.URL).Token("a")}
	}, func(ctx context.Context) {
		got := echoOf(ctx, t, httpclient.Use("api").Token("b"), "GET", "x")
		if got.URL != "/x" || got.Header.Get("Authorization") != "Bearer b" || got.Header.Get("User-Agent") != "acme/1" {
			t.Errorf("got %+v", got)
		}
		if got := echoOf(ctx, t, httpclient.Use("api"), "GET", "x"); got.Header.Get("Authorization") != "Bearer a" {
			t.Errorf("got %+v", got)
		}
		for _, name := range []string{"nope", ""} {
			if _, err := httpclient.Use(name).Get(ctx, "/x"); !errors.Is(err, httpclient.ErrUnknownClient) {
				t.Errorf("Use(%q): got %v", name, err)
			}
		}
	})
	if _, err := httpclient.Get(t.Context(), srv.URL); err == nil {
		t.Error("a request outside an app was sent")
	}
}

func TestInvalidConfiguration(t *testing.T) {
	for name, tt := range map[string]struct {
		env    map[string]string
		client *httpclient.Client
		want   string
	}{
		"timeout":         {env: map[string]string{"HTTPCLIENT_TIMEOUT": "-1s"}, want: "HTTPCLIENT_TIMEOUT"},
		"connect timeout": {env: map[string]string{"HTTPCLIENT_CONNECT_TIMEOUT": "-1s"}, want: "HTTPCLIENT_CONNECT_TIMEOUT"},
		"user agent":      {env: map[string]string{"HTTPCLIENT_USER_AGENT": "a\nb"}, want: "HTTPCLIENT_USER_AGENT"},
		"base URL":        {client: httpclient.BaseURL("api.secret.com"), want: `client "api": its BaseURL`},
		"token":           {client: httpclient.Token("secret\n"), want: "Authorization"},
		"negative":        {client: httpclient.Timeout(-1), want: "Timeout must not be negative"},
		"empty token":     {client: httpclient.Token(""), want: "Token got an empty token"},
		"use":             {client: httpclient.Use("other"), want: "another function than Use"},
		"nil transport":   {client: httpclient.Transport(nil), want: "Transport got nil"},
		"nil":             {want: `client "api": it is nil`},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := origo.New(origo.Options[core.App]{
				Env: origo.NewEnv(tt.env),
				Configure: func(cfg *origo.Config, _ *origo.Env) {
					if tt.env == nil {
						origo.Section[httpclient.Config](cfg).Clients = map[string]*httpclient.Client{"api": tt.client}
					}
				},
			})
			if err == nil || !strings.Contains(err.Error(), tt.want) || strings.Contains(err.Error(), "secret") {
				t.Errorf("got %v, want %q", err, tt.want)
			}
		})
	}
}

func TestInvalidRequests(t *testing.T) {
	inApp(t, nil, func(ctx context.Context) {
		file := httpclient.AttachData([]byte("x"), "a.txt")
		for name, tt := range map[string]struct {
			client      *httpclient.Client
			method, url string
			want        string
		}{
			"relative":          {httpclient.AcceptJSON(), "GET", "/users?k=secret", "/users is not absolute"},
			"scheme":            {httpclient.AcceptJSON(), "GET", "ftp://u:secret@h/x", "ftp://h/x must start with"},
			"no host":           {httpclient.AcceptJSON(), "GET", "http:///x", "has no host"},
			"port":              {httpclient.AcceptJSON(), "GET", "https://u:secret/x@h", "not valid: invalid port"},
			"method":            {httpclient.AcceptJSON(), "G T", "https://h/x?k=secret", "https://h/x is not valid"},
			"header":            {httpclient.Header("X Y", "secret"), "GET", "https://h", "not a valid header name"},
			"json":              {httpclient.JSON(func() {}), "POST", "https://h", "can't be encoded"},
			"placeholder":       {httpclient.URLParameters(map[string]string{"a": "1"}), "GET", "https://h/{b}", "{b} placeholder without a value"},
			"no parameters":     {httpclient.AcceptJSON(), "GET", "https://h/{a}?q=secret", "{a} placeholder without a value"},
			"empty token":       {httpclient.Token(""), "GET", "https://h", "Token got an empty token"},
			"empty parameter":   {httpclient.URLParameters(map[string]string{"a": ""}), "GET", "https://h/{a}", `can't be ""`},
			"parent parameter":  {httpclient.URLParameters(map[string]string{"a": ".."}), "GET", "https://h/{a}", `can't be ".."`},
			"file and JSON":     {httpclient.JSON(1).Attach("f", file), "POST", "https://h", "can't be attached"},
			"file name":         {httpclient.Attach("f", file.As("a\r\nX: 1")), "POST", "https://h", "control characters"},
			"missing file":      {httpclient.Attach("f", httpclient.AttachFile("missing.txt")).Retry(3), "POST", "https://h", "can't be read"},
			"zero attachment":   {httpclient.Attach("f", httpclient.Attachment{}), "POST", "https://h", "attachment is empty"},
			"first error wins":  {httpclient.Timeout(-1).TotalTimeout(-1), "GET", "https://h", ": Timeout must"},
			"negative connect":  {httpclient.ConnectTimeout(-1), "GET", "https://h", "ConnectTimeout must"},
			"error of the hook": {httpclient.Retry(3).BeforeSending(func(*http.Request) error { return errors.New("no key") }), "GET", "https://h", "no key"},
		} {
			_, err := tt.client.Send(ctx, tt.method, tt.url)
			if err == nil || !strings.Contains(err.Error(), tt.want) || strings.Contains(err.Error(), "secret") {
				t.Errorf("%s: got %v, want %q", name, err, tt.want)
			}
			if _, ok := errors.AsType[*httpclient.ConnectionError](err); ok {
				t.Errorf("%s: got a ConnectionError", name)
			}
		}
	})
}

func TestMultipart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "q3.csv")
	if err := os.WriteFile(path, []byte("a,b"), 0o600); err != nil {
		t.Fatal(err)
	}
	var attempts atomic.Int32
	srv := serve(t, func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseMultipartForm(1 << 20); err != nil {
			t.Error(err)
			return
		}
		for field, want := range map[string]string{"report": "q3.csv text/csv a,b", `a"b`: "x.json application/json {}"} {
			f, header, err := r.FormFile(field)
			if err != nil {
				t.Error(err)
				continue
			}
			contents, _ := io.ReadAll(f)
			if got := header.Filename + " " + header.Header.Get("Content-Type") + " " + string(contents); got != want {
				t.Errorf("%s: got %q, want %q", field, got, want)
			}
		}
		if r.FormValue("quarter") != "Q3" {
			t.Errorf("fields: %v", r.Form)
		}
		if attempts.Add(1) == 1 {
			w.WriteHeader(500)
		}
	})
	inApp(t, nil, func(ctx context.Context) {
		_, err := httpclient.Form(url.Values{"quarter": {"Q3"}}).
			Attach("report", httpclient.AttachFile(path).WithMime("text/csv")).
			Attach(`a"b`, httpclient.AttachData([]byte("{}"), "x.json")).
			Header("Content-Type", "wrong").Retry(2).Post(ctx, srv.URL)
		if err != nil || attempts.Load() != 2 {
			t.Errorf("attempts %d, error %v", attempts.Load(), err)
		}
	})
}

func TestStatuses(t *testing.T) {
	srv := serve(t, func(w http.ResponseWriter, r *http.Request) {
		var status int
		_, _ = fmt.Sscanf(r.URL.Path, "/%d", &status)
		w.WriteHeader(status)
		_, _ = io.WriteString(w, "body-secret")
	})
	inApp(t, nil, func(ctx context.Context) {
		for status, want := range map[int]struct{ successful, redirect, clientError, serverError, permanent, unavailable bool }{
			201: {successful: true},
			304: {redirect: true},
			404: {clientError: true, permanent: true},
			401: {clientError: true, permanent: true},
			409: {clientError: true},
			429: {clientError: true, unavailable: true},
			500: {serverError: true},
			503: {serverError: true, unavailable: true},
		} {
			u := fmt.Sprintf("%s/%d?key=query-secret", strings.Replace(srv.URL, "http://", "http://user:pw-secret@", 1), status)
			res, err := httpclient.Get(ctx, u)
			if err != nil {
				t.Errorf("%d: %v", status, err)
				continue
			}
			if res.Successful() != want.successful || res.Redirect() != want.redirect || res.ClientError() != want.clientError ||
				res.ServerError() != want.serverError || res.Failed() != (want.clientError || want.serverError) {
				t.Errorf("%d: the response says otherwise", status)
			}
			_, err = httpclient.EnsureSuccessful().Get(ctx, u)
			if want.successful {
				if err != nil || res.EnsureSuccessful() != nil {
					t.Errorf("%d: %v", status, err)
				}
				continue
			}
			failed, ok := errors.AsType[*httpclient.StatusError](err)
			if !ok || failed.Response.Status != status || failed.Permanent() != want.permanent {
				t.Errorf("%d: got %#v", status, err)
				continue
			}
			if status != 304 && failed.Response.Text() != "body-secret" {
				t.Errorf("%d: body %q", status, failed.Response.Text())
			}
			text := fmt.Sprintf("httpclient: GET %s/%d returned %d %s", srv.URL, status, status, http.StatusText(status))
			if err.Error() != text || res.EnsureSuccessful().Error() != text {
				t.Errorf("got %q, want %q", err, text)
			}
			public, ok := errors.AsType[*core.Error](err)
			if ok != want.unavailable || ok && public.Category != core.CategoryUnavailable {
				t.Errorf("%d: public error %v", status, public)
			}
		}
	})
}

func TestJSONFailuresDoNotQuoteTheBody(t *testing.T) {
	type repo struct{ Stars int }
	for body, want := range map[string]string{
		"":                       "it is empty",
		`{"Stars":"secret"}`:     "does not fit the Go type int",
		`{"Stars":1,"Stars":2}`:  "not valid JSON at byte",
		`{"secret":secret}`:      "not valid JSON at byte",
		`["secret"]`:             "does not fit the Go type httpclient_test.repo",
		`{"Stars":1,"Extra":{}}`: "",
	} {
		srv := serve(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, body) })
		inApp(t, nil, func(ctx context.Context) {
			got, err := httpclient.GetJSON[repo](ctx, srv.URL+"/r?k=secret")
			if want == "" {
				if err != nil || got.Stars != 1 {
					t.Errorf("%s: got %+v, %v", body, got, err)
				}
				return
			}
			failed, ok := errors.AsType[*httpclient.DecodeError](err)
			if !ok || failed.Response.Text() != body || !strings.Contains(err.Error(), want) || strings.Contains(err.Error(), "secret") ||
				!strings.HasPrefix(err.Error(), "httpclient: the body of GET "+srv.URL+"/r (200) can't be decoded as httpclient_test.repo: ") {
				t.Errorf("%s: got %v, want %q", body, err, want)
			}
		})
	}
}

// attempts sends a request through a transport that answers with each of responses in turn, the
// last one again, and returns when each attempt was made.
func attempts(ctx context.Context, c *httpclient.Client, responses ...func() (*http.Response, error)) ([]time.Duration, error) {
	started := time.Now()
	var at []time.Duration
	_, err := c.Transport(roundTripper(func(*http.Request) (*http.Response, error) {
		at = append(at, time.Since(started))
		return responses[min(len(at), len(responses))-1]()
	})).Get(ctx, "https://api.example.com/x")
	return at, err
}

func status(code int, header ...string) func() (*http.Response, error) {
	return func() (*http.Response, error) {
		h := http.Header{}
		if len(header) == 2 {
			h.Set(header[0], header[1])
		}
		return answer(code, h, ""), nil
	}
}

func unreachable() (*http.Response, error) { return nil, errors.New("refused") }

func TestRetryWaits(t *testing.T) {
	const ms = time.Millisecond
	for name, tt := range map[string]struct {
		client    *httpclient.Client
		responses []func() (*http.Response, error)
		at        []time.Duration
		status    int // 0 is success, -1 a connection error
	}{
		"no retry without Retry": {httpclient.EnsureSuccessful(), []func() (*http.Response, error){status(503)}, []time.Duration{0}, 503},
		"until a success":        {httpclient.Retry(5, 100*ms, 200*ms), []func() (*http.Response, error){unreachable, status(500), status(502), status(200)}, []time.Duration{0, 100 * ms, 300 * ms, 500 * ms}, 0},
		"the last error":         {httpclient.Retry(3), []func() (*http.Response, error){status(500), unreachable, status(404)}, []time.Duration{0, 0, 0}, 404},
		"connection error":       {httpclient.Retry(2, ms), []func() (*http.Response, error){unreachable}, []time.Duration{0, ms}, -1},
		"Retry-After is longer":  {httpclient.Retry(2, ms), []func() (*http.Response, error){status(429, "Retry-After", "3"), status(200)}, []time.Duration{0, 3 * time.Second}, 0},
		"Retry-After is shorter": {httpclient.Retry(2, 5*time.Second), []func() (*http.Response, error){status(503, "Retry-After", "3"), status(200)}, []time.Duration{0, 5 * time.Second}, 0},
		"Retry-After of a 500":   {httpclient.Retry(2, ms), []func() (*http.Response, error){status(500, "Retry-After", "3"), status(200)}, []time.Duration{0, ms}, 0},
		"Retry-After too long":   {httpclient.Retry(2, ms), []func() (*http.Response, error){status(429, "Retry-After", "31")}, []time.Duration{0}, 429},
		"Retry-After huge":       {httpclient.Retry(2, ms), []func() (*http.Response, error){status(429, "Retry-After", "99999999999999999")}, []time.Duration{0}, 429},
		"Retry-After as a date":  {httpclient.Retry(2, ms), []func() (*http.Response, error){status(503, "Retry-After", "Sat, 01 Jan 2000 00:00:07 GMT"), status(200)}, []time.Duration{0, 7 * time.Second}, 0},
		"total timeout":          {httpclient.Retry(9, 2*time.Second).TotalTimeout(5 * time.Second), []func() (*http.Response, error){status(500)}, []time.Duration{0, 2 * time.Second, 4 * time.Second}, 500},
		"total beats timeout":    {httpclient.Retry(2).Timeout(time.Second).TotalTimeout(9 * time.Second), []func() (*http.Response, error){status(429, "Retry-After", "8"), status(200)}, []time.Duration{0, 8 * time.Second}, 0},
		"RetryWhen": {httpclient.Retry(9).RetryWhen(func(err error, attempt int) bool {
			failed, ok := errors.AsType[*httpclient.StatusError](err)
			return ok && !failed.Permanent() && attempt < 3
		}), []func() (*http.Response, error){status(500), status(404)}, []time.Duration{0, 0}, 404},
	} {
		t.Run(name, func(t *testing.T) {
			// The clock of a bubble starts on 1 January 2000.
			synctest.Test(t, func(t *testing.T) {
				inApp(t, nil, func(ctx context.Context) {
					at, err := attempts(ctx, tt.client, tt.responses...)
					if fmt.Sprint(at) != fmt.Sprint(tt.at) {
						t.Errorf("attempts at %v, want %v", at, tt.at)
					}
					failed, isStatus := errors.AsType[*httpclient.StatusError](err)
					_, isConnection := errors.AsType[*httpclient.ConnectionError](err)
					if tt.status == 0 && err != nil || isConnection != (tt.status == -1) || isStatus != (tt.status > 0) || isStatus && failed.Response.Status != tt.status {
						t.Errorf("got %v, want %d", err, tt.status)
					}
				})
			})
		})
	}
}

func TestRetryEndsWithItsContext(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		inApp(t, nil, func(ctx context.Context) {
			cause := errors.New("the visitor left")
			ctx, cancel := context.WithCancelCause(ctx)
			time.AfterFunc(time.Second, func() { cancel(cause) })
			at, err := attempts(ctx, httpclient.Retry(9, time.Minute), status(500))
			if len(at) != 1 || !errors.Is(err, cause) || !errors.Is(err, context.Canceled) || !strings.HasSuffix(err.Error(), "failed: the visitor left") {
				t.Errorf("attempts at %v, error %v", at, err)
			}
		})
	})
}

func TestTimeouts(t *testing.T) {
	hang := roundTripper(func(req *http.Request) (*http.Response, error) {
		<-req.Context().Done()
		return nil, req.Context().Err()
	})
	for name, tt := range map[string]struct {
		client *httpclient.Client
		want   time.Duration
	}{
		"default":        {httpclient.AcceptJSON(), 30 * time.Second},
		"timeout":        {httpclient.Timeout(time.Second), time.Second},
		"each attempt":   {httpclient.Timeout(time.Second).Retry(3, time.Second), 5 * time.Second},
		"total timeout":  {httpclient.Timeout(4 * time.Second).Retry(9).TotalTimeout(6 * time.Second), 6 * time.Second},
		"without limits": {httpclient.Timeout(0).TotalTimeout(time.Minute), time.Minute},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				inApp(t, nil, func(ctx context.Context) {
					started := time.Now()
					_, err := tt.client.Transport(hang).Get(ctx, "https://api.example.com/x")
					failed, ok := errors.AsType[*httpclient.ConnectionError](err)
					if !ok || !failed.Timeout() || !errors.Is(err, context.DeadlineExceeded) || !strings.HasSuffix(err.Error(), "it timed out") {
						t.Fatalf("got %v", err)
					}
					if took := time.Since(started); took != tt.want {
						t.Errorf("took %v, want %v", took, tt.want)
					}
				})
			})
		})
	}
}

func TestConnectTimeout(t *testing.T) {
	// No local address refuses to answer, so the timeout is one that no dial meets.
	srv := echo(t)
	inApp(t, func(cfg *httpclient.Config) { cfg.ConnectTimeout = time.Nanosecond }, func(ctx context.Context) {
		_, err := httpclient.Get(ctx, srv.URL)
		if failed, ok := errors.AsType[*httpclient.ConnectionError](err); !ok || !failed.Timeout() {
			t.Errorf("got %v", err)
		}
		if _, err := httpclient.ConnectTimeout(0).Get(ctx, srv.URL); err != nil {
			t.Error(err)
		}
	})
}

func TestConnectionErrors(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closed := "http://" + l.Addr().String()
	_ = l.Close()
	redirect := serve(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Location", "https://h/%zz?token=secret")
		w.WriteHeader(302)
	})
	garbage := serve(t, func(w http.ResponseWriter, _ *http.Request) {
		conn, _, err := http.NewResponseController(w).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		_, _ = io.WriteString(conn, "HTTP/1.1 200 OK\r\nset-cookie secret\r\n\r\n")
		_ = conn.Close()
	})
	inApp(t, nil, func(ctx context.Context) {
		for _, target := range []string{closed, redirect.URL, garbage.URL} {
			_, err := httpclient.QueryParam("key", "secret").Post(ctx, strings.Replace(target, "http://", "http://u:secret@", 1)+"/p")
			failed, ok := errors.AsType[*httpclient.ConnectionError](err)
			if !ok || failed.Method != "POST" && failed.Method != "GET" || failed.URL != target+"/p" || strings.Contains(err.Error(), "secret") {
				t.Errorf("got %v", err)
			}
			if public, ok := errors.AsType[*core.Error](err); !ok || public.Category != core.CategoryUnavailable {
				t.Errorf("%v is not unavailable", err)
			}
		}
	})
}

func TestRedirects(t *testing.T) {
	other := echo(t)
	// Another name of the same machine, so another host for net/http.
	otherHost := strings.Replace(other.URL, "127.0.0.1", "localhost", 1)
	srv := serve(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/other":
			http.Redirect(w, r, otherHost+"/landed", http.StatusTemporaryRedirect)
		case "/port":
			http.Redirect(w, r, other.URL+"/landed", http.StatusTemporaryRedirect)
		case "/same":
			http.Redirect(w, r, "/landed", http.StatusTemporaryRedirect)
		case "/landed":
			_, _ = io.WriteString(w, r.Header.Get("Authorization"))
		default:
			http.Redirect(w, r, r.URL.Path+"x", http.StatusFound)
		}
	})
	inApp(t, nil, func(ctx context.Context) {
		c := httpclient.BaseURL(srv.URL).Token("secret").Header("Cookie", "a=b").Header("X-Api-Key", "secret").
			UserAgent("test/1").JSON(1).BeforeSending(func(r *http.Request) error {
			r.Header.Set("X-Signature", "secret")
			return nil
		})
		// Another port of the same machine is another origin too.
		for _, path := range []string{"/other", "/port"} {
			got := echoOf(ctx, t, c, "POST", path+"?key=secret")
			if got.Method != "POST" || got.Body != "1" || got.Header.Get("Content-Type") != "application/json" || got.Header.Get("User-Agent") != "test/1" {
				t.Errorf("%s: another host got %+v", path, got)
			}
			if text := fmt.Sprint(got.Header); strings.Contains(text, "secret") || strings.Contains(text, "a=b") {
				t.Errorf("%s: another host got %s", path, text)
			}
		}
		trusted := c.CheckRedirect(func(r *http.Request, via []*http.Request) error {
			r.Header.Set("X-Api-Key", via[0].Header.Get("X-Api-Key"))
			return nil
		})
		if got := echoOf(ctx, t, trusted, "POST", "/other"); got.Header.Get("X-Api-Key") != "secret" {
			t.Errorf("a trusted host got %+v", got)
		}
		res, err := c.Post(ctx, "/same")
		if err != nil || res.Text() != "Bearer secret" || res.URL.Path != "/landed" {
			t.Errorf("the same host got %+v, %v", res, err)
		}
		if _, err := c.Get(ctx, "/loop"); err == nil || !strings.Contains(err.Error(), "stopped after 10 redirects") {
			t.Errorf("got %v", err)
		}
		res, err = c.CheckRedirect(func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }).Get(ctx, "/other")
		if err != nil || res.Status != 307 || !res.Redirect() {
			t.Errorf("got %+v, %v", res, err)
		}
	})
}

func TestRetryReplaysTheBody(t *testing.T) {
	var mu sync.Mutex
	var bodies []string
	srv := serve(t, func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		defer mu.Unlock()
		bodies = append(bodies, string(body))
		if len(bodies) < 3 {
			w.WriteHeader(502)
		}
	})
	inApp(t, nil, func(ctx context.Context) {
		if _, err := httpclient.JSON("order").Retry(3).Post(ctx, srv.URL); err != nil {
			t.Error(err)
		}
		if got := strings.Join(bodies, " "); got != `"order" "order" "order"` {
			t.Errorf("bodies: %s", got)
		}
	})
}

func TestBodyLimit(t *testing.T) {
	srv := serve(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/500" {
			w.WriteHeader(500)
		}
		chunk := bytes.Repeat([]byte("x"), 1<<20)
		for range httpclient.MaxBodyBytes >> 20 {
			_, _ = w.Write(chunk)
		}
		if r.URL.Path != "/ok" {
			_, _ = w.Write([]byte("x"))
		}
	})
	inApp(t, nil, func(ctx context.Context) {
		if res, err := httpclient.Get(ctx, srv.URL+"/ok"); err != nil || len(res.Body) != httpclient.MaxBodyBytes {
			t.Errorf("got %v", err)
		}
		if _, err := httpclient.Get(ctx, srv.URL+"/large"); !errors.Is(err, httpclient.ErrBodyTooLarge) {
			t.Errorf("got %v", err)
		}
		if _, err := httpclient.EnsureSuccessful().Get(ctx, srv.URL+"/500"); !strings.Contains(fmt.Sprint(err), "returned 500") {
			t.Errorf("got %v", err)
		}
		res, err := httpclient.Stream(ctx, "GET", srv.URL+"/large")
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		if n, err := io.Copy(io.Discard, res.Body); err != nil || n != httpclient.MaxBodyBytes+1 {
			t.Errorf("read %d, %v", n, err)
		}
	})
}

// slowBody sends one byte after each of waits.
type slowBody struct {
	ctx   context.Context
	waits []time.Duration
}

func (b *slowBody) Read(p []byte) (int, error) {
	if len(b.waits) == 0 {
		return 0, io.EOF
	}
	select {
	case <-time.After(b.waits[0]):
	case <-b.ctx.Done():
		return 0, b.ctx.Err()
	}
	b.waits = b.waits[1:]
	return copy(p, "x"), nil
}

func (b *slowBody) Close() error { return nil }

func TestStreamTimesOutOnlyWhileWaiting(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		inApp(t, nil, func(ctx context.Context) {
			read := func(waits ...time.Duration) (string, error) {
				res, err := httpclient.Timeout(2*time.Second).Transport(roundTripper(func(req *http.Request) (*http.Response, error) {
					return &http.Response{StatusCode: 200, Body: &slowBody{req.Context(), waits}}, nil
				})).Stream(ctx, "GET", "https://api.example.com/export?key=secret")
				if err != nil {
					t.Fatal(err)
				}
				defer res.Body.Close()
				body, err := io.ReadAll(res.Body)
				return string(body), err
			}
			if got, err := read(time.Second, time.Second, time.Second, time.Second); got != "xxxx" || err != nil {
				t.Errorf("got %q, %v", got, err)
			}
			got, err := read(time.Second, 3*time.Second)
			failed, ok := errors.AsType[*httpclient.ConnectionError](err)
			if got != "x" || !ok || !failed.Timeout() || err.Error() != "httpclient: GET https://api.example.com/export failed: it timed out" {
				t.Errorf("got %q, %v", got, err)
			}
		})
	})
}

func TestFailedStream(t *testing.T) {
	srv := serve(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(400)
		_, _ = w.Write(bytes.Repeat([]byte("x"), 1<<20))
	})
	inApp(t, nil, func(ctx context.Context) {
		res, err := httpclient.EnsureSuccessful().Stream(ctx, "GET", srv.URL)
		if res != nil {
			_ = res.Body.Close()
			t.Error("got a response")
		}
		if failed, ok := errors.AsType[*httpclient.StatusError](err); !ok || len(failed.Response.Body) != 8<<10 {
			t.Errorf("got %v", err)
		}
	})
}

func TestHooks(t *testing.T) {
	srv := serve(t, func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if r.Header.Get("X-Signature") != "signed:"+string(body) {
			w.WriteHeader(401)
		}
	})
	inApp(t, nil, func(ctx context.Context) {
		var sent int
		var got []int
		_, err := httpclient.Body([]byte("payload"), "text/plain").Retry(2).
			BeforeSending(func(req *http.Request) error {
				body, err := req.GetBody()
				if err != nil {
					return err
				}
				defer body.Close()
				contents, err := io.ReadAll(body)
				if sent++; sent == 2 {
					req.Header.Set("X-Signature", "signed:"+string(contents))
				}
				return err
			}).
			AfterResponse(func(res *httpclient.Response) { got = append(got, res.Status) }).
			Post(ctx, srv.URL)
		if err != nil || fmt.Sprint(got) != "[401 200]" {
			t.Errorf("got %v, %v", got, err)
		}

		// A hook of a shared client also gets requests without a body.
		signed := httpclient.BeforeSending(func(req *http.Request) error {
			body, err := req.GetBody()
			if err != nil {
				return err
			}
			defer body.Close()
			contents, err := io.ReadAll(body)
			req.Header.Set("X-Signature", "signed:"+string(contents))
			return err
		}).EnsureSuccessful()
		for _, method := range []string{"GET", "HEAD", "POST", "DELETE"} {
			if _, err := signed.Send(ctx, method, srv.URL); err != nil {
				t.Error(err)
			}
		}
	})
}

// core answers unavailable without a log line, so the client has to write one.
func TestUnavailableIsLogged(t *testing.T) {
	var logged bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logged, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	const target = "https://api.example.com/x?key=secret"
	send := func(ctx context.Context, c *httpclient.Client, answer func() (*http.Response, error)) (*httpclient.Response, error) {
		return c.Transport(roundTripper(func(*http.Request) (*http.Response, error) { return answer() })).Get(ctx, target)
	}
	for name, tt := range map[string]struct {
		request func(ctx context.Context) error
		want    string // "" is no line
	}{
		"connection error": {func(ctx context.Context) error {
			_, err := send(ctx, httpclient.Retry(3), unreachable)
			return err
		}, "failed: refused"},
		"503": {func(ctx context.Context) error {
			_, err := send(ctx, httpclient.Retry(3), status(503))
			return err
		}, "returned 503 Service Unavailable"},
		"429 of a response": {func(ctx context.Context) error {
			res, err := send(ctx, httpclient.AcceptJSON(), status(429))
			if err != nil {
				return err
			}
			return res.EnsureSuccessful()
		}, "returned 429 Too Many Requests"},
		"deadline of the command": {func(ctx context.Context) error {
			ctx, cancel := context.WithTimeout(ctx, time.Second)
			defer cancel()
			_, err := send(ctx, httpclient.Retry(3, time.Minute), status(500))
			return err
		}, "failed: context deadline exceeded"},
		"stream that stops": {func(ctx context.Context) error {
			res, err := httpclient.Timeout(time.Second).Transport(roundTripper(func(req *http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: 200, Body: &slowBody{req.Context(), []time.Duration{time.Minute}}}, nil
			})).Stream(ctx, "GET", target)
			if err != nil {
				return err
			}
			defer res.Body.Close()
			_, err = io.ReadAll(res.Body)
			return err
		}, "failed: it timed out"},
		"404, which core logs": {func(ctx context.Context) error {
			_, err := send(ctx, httpclient.EnsureSuccessful(), status(404))
			return err
		}, ""},
		"canceled": {func(ctx context.Context) error {
			ctx, cancel := context.WithCancel(ctx)
			cancel()
			_, err := send(ctx, httpclient.AcceptJSON(), unreachable)
			return err
		}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			logged.Reset()
			synctest.Test(t, func(t *testing.T) {
				inApp(t, nil, func(ctx context.Context) {
					if err := tt.request(ctx); err == nil {
						t.Error("no error")
					}
				})
			})
			got := logged.String()
			if tt.want == "" && got != "" || tt.want != "" && (strings.Count(got, "\n") != 1 || !strings.Contains(got, "level=WARN") || !strings.Contains(got, tt.want)) || strings.Contains(got, "secret") {
				t.Errorf("log %q, want one line with %q", got, tt.want)
			}
		})
	}
}

func TestLogsAndErrorsAreRedacted(t *testing.T) {
	var logged bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logged, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(previous) })
	srv := serve(t, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(404) })
	inApp(t, nil, func(ctx context.Context) {
		_, err := httpclient.EnsureSuccessful().Get(ctx, srv.URL+"/path?key=secret")
		if err == nil || !strings.Contains(logged.String(), "url="+srv.URL+"/path status=404") {
			t.Errorf("error %v, log %s", err, logged.String())
		}
		for _, target := range []string{srv.URL + "/secret", "http://127.0.0.1:1/secret", "/secret", "https://h/%zzsecret"} {
			_, err := httpclient.RedactURL().EnsureSuccessful().Get(ctx, target)
			if err == nil || strings.Contains(err.Error(), "secret") {
				t.Errorf("got %v", err)
			}
		}
	})
	if strings.Contains(logged.String(), "secret") {
		t.Errorf("log: %s", logged.String())
	}
}

func FuzzURLParameters(f *testing.F) {
	for _, seed := range []string{"acme", "..", "a/../b", "%2e%2e", "a?b#c", "é\x00\xff", "{a}"} {
		f.Add(seed)
	}
	var got *url.URL
	c := httpclient.Transport(roundTripper(func(req *http.Request) (*http.Response, error) {
		got = req.URL
		return answer(200, http.Header{}, ""), nil
	}))
	f.Fuzz(func(t *testing.T, value string) {
		inApp(t, nil, func(ctx context.Context) {
			_, err := c.URLParameters(map[string]string{"v": value}).Get(ctx, "https://h/a/{v}/b?q=1")
			if value == "" || value == "." || value == ".." {
				if err == nil {
					t.Errorf("%q was sent", value)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got.Host != "h" || got.Path != "/a/"+value+"/b" || strings.Count(got.EscapedPath(), "/") != 3 || got.RawQuery != "q=1" {
				t.Errorf("%q became %s", value, got)
			}
		})
	})
}

func TestHostHeader(t *testing.T) {
	srv := serve(t, func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, r.Host) })
	inApp(t, nil, func(ctx context.Context) {
		if res, err := httpclient.Header("host", "tenant.example.com").Get(ctx, srv.URL); err != nil || res.Text() != "tenant.example.com" {
			t.Errorf("got %+v, %v", res, err)
		}
	})
}

func TestConnectionsAreReused(t *testing.T) {
	var opened atomic.Int32
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { time.Sleep(time.Millisecond) }))
	srv.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			opened.Add(1)
		}
	}
	srv.Start()
	defer srv.Close()
	inApp(t, nil, func(ctx context.Context) {
		var wg sync.WaitGroup
		for range 20 {
			wg.Go(func() {
				for range 25 {
					if _, err := httpclient.Get(ctx, srv.URL); err != nil {
						t.Error(err)
					}
				}
			})
		}
		wg.Wait()
	})
	if got := opened.Load(); got > 60 {
		t.Errorf("500 requests, 20 at a time, opened %d connections", got)
	}
}
