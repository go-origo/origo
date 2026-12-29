package postmark_test

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/mail"
	"github.com/go-origo/origo/mail/mailtest"
	"github.com/go-origo/origo/mail/postmark"
)

const token = "0a1b2c3d-supersecret-4e5f"

type request struct {
	method, path string
	header       http.Header
	body         jsontext.Value
}

// server is a fake Postmark API that records requests and answers with status and answer.
type server struct {
	*httptest.Server
	mu       sync.Mutex
	requests []request
}

func newServer(t *testing.T, status int, answer string) *server {
	t.Helper()
	s := &server{}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		s.mu.Lock()
		s.requests = append(s.requests, request{r.Method, r.URL.Path, r.Header, raw})
		s.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, answer)
	}))
	t.Cleanup(s.Close)
	return s
}

func accepting(t *testing.T) *server {
	return newServer(t, http.StatusOK, `{"To":"to@example.com","MessageID":"b7bc2f4a-e38e-4336-af7d-e6c392c2f817","ErrorCode":0,"Message":"OK"}`)
}

func (s *server) all() []request {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.requests
}

func transport(t *testing.T, s *server) *postmark.Transport {
	t.Helper()
	tr, err := postmark.NewTransport(token, postmark.WithBaseURL(s.URL+"/"), postmark.WithHTTPClient(s.Client()))
	if err != nil {
		t.Fatal(err)
	}
	return tr
}

func message() mail.Message {
	return mail.Message{From: mail.NamedAddr("Acme", "from@example.com"), To: []mail.Address{mail.Addr("to@example.com")}, Subject: "Hello", Text: "hi"}
}

func TestContract(t *testing.T) {
	mailtest.Run(t, transport(t, accepting(t)))
}

func TestRequest(t *testing.T) {
	full := message()
	full.To = append(full.To, mail.NamedAddr("Zoë, Q.", "z@example.com"))
	full.Cc = []mail.Address{mail.Addr("cc@example.com")}
	full.Bcc = []mail.Address{mail.Addr("bcc@example.com")}
	full.ReplyTo = []mail.Address{mail.NamedAddr(`Say "hi"`, "reply@example.com"), mail.Addr("second@example.com")}
	full.HTML = `<img src="cid:logo">`
	full.Headers = map[string]string{"X-Entity-Ref-ID": "42", "List-Unsubscribe": "<https://example.com/u>"}
	full.Tags = []string{"order", "shipping", "order", "User"}
	full.Metadata = map[string]string{"user": "7"}
	full.Attachments = []mail.Attachment{
		mail.AttachBytes("invoice.pdf", "application/pdf", []byte("%PDF")),
		{Filename: "logo.png", ContentType: "image/png", Data: []byte{0x89, 'P'}, Inline: true, ContentID: "<logo>"},
		{Filename: "notes", Data: []byte("n")},
	}
	for _, tt := range []struct {
		golden string
		msg    mail.Message
	}{{"minimal", message()}, {"full", full}} {
		t.Run(tt.golden, func(t *testing.T) {
			s := accepting(t)
			if err := transport(t, s).Send(t.Context(), tt.msg); err != nil {
				t.Fatal(err)
			}
			r := s.all()[0]
			if r.method != http.MethodPost || r.path != "/email" || r.header.Get("X-Postmark-Server-Token") != token ||
				r.header.Get("Content-Type") != "application/json" || r.header.Get("Accept") != "application/json" {
				t.Fatalf("request: %s %s %v", r.method, r.path, r.header)
			}
			if err := r.body.Indent(jsontext.WithIndent("  ")); err != nil {
				t.Fatal(err)
			}
			want, err := os.ReadFile("testdata/" + tt.golden + ".json")
			if err != nil {
				t.Fatal(err)
			}
			if got := string(r.body) + "\n"; got != string(want) {
				t.Errorf("body:\n%swant:\n%s", got, want)
			}
		})
	}
	if len(full.Metadata) != 1 {
		t.Errorf("Send changed the metadata of the message: %v", full.Metadata)
	}
}

func TestRecipientLimit(t *testing.T) {
	for _, tt := range []struct {
		to, cc, bcc int
		ok          bool
	}{{50, 0, 0, true}, {20, 20, 10, true}, {51, 0, 0, false}, {20, 20, 11, false}} {
		s := accepting(t)
		m := message()
		many := func(n int) []mail.Address {
			out := make([]mail.Address, n)
			for i := range out {
				out[i] = mail.Addr("a@example.com")
			}
			return out
		}
		m.To, m.Cc, m.Bcc = many(tt.to), many(tt.cc), many(tt.bcc)
		err := transport(t, s).Send(t.Context(), m)
		if tt.ok {
			if err != nil || len(s.all()) != 1 {
				t.Errorf("%+v: %v, %d requests", tt, err, len(s.all()))
			}
			continue
		}
		// Not ErrInvalidMessage, with which a failover would not try the next mailer.
		if !errors.Is(err, mail.ErrDelivery) || !errors.Is(err, mail.ErrRejected) || errors.Is(err, mail.ErrInvalidMessage) || len(s.all()) != 0 {
			t.Errorf("%+v: %v, %d requests", tt, err, len(s.all()))
		}
	}
}

func TestTagLimits(t *testing.T) {
	entries := func(n int) map[string]string {
		m := map[string]string{}
		for i := range n {
			m["k"+strconv.Itoa(i)] = "v"
		}
		return m
	}
	for _, tt := range []struct {
		name     string
		tags     []string
		metadata map[string]string
		want     string // in the error, or empty for a message that is sent
	}{
		{"longest", []string{strings.Repeat("\u00eb", 1000), strings.Repeat("\u00eb", 20)}, map[string]string{"k": strings.Repeat("\u00eb", 80)}, ""},
		{"most entries", []string{"order", "k0", "extra"}, entries(9), ""},
		{"first tag", []string{strings.Repeat("a", 1001)}, nil, "1000 characters"},
		{"second tag", []string{"order", "a long second tag that has spaces"}, nil, "20 characters"},
		{"metadata name", nil, map[string]string{strings.Repeat("a", 21): "v"}, "20 characters"},
		{"metadata value", nil, map[string]string{"k": strings.Repeat("a", 81)}, "values of at most 80"},
		{"metadata entries", nil, entries(11), "10 metadata entries"},
		{"tags and metadata together", []string{"order", "extra"}, entries(10), "10 metadata entries"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s := accepting(t)
			m := message()
			m.Tags, m.Metadata = tt.tags, tt.metadata
			err := transport(t, s).Send(t.Context(), m)
			if tt.want == "" {
				if err != nil || len(s.all()) != 1 {
					t.Fatalf("%v, %d requests", err, len(s.all()))
				}
				return
			}
			if !errors.Is(err, mail.ErrDelivery) || !errors.Is(err, mail.ErrRejected) || errors.Is(err, mail.ErrInvalidMessage) ||
				!strings.Contains(err.Error(), tt.want) || len(s.all()) != 0 {
				t.Fatalf("%v, %d requests", err, len(s.all()))
			}
		})
	}
}

// Postmark delivers to the active recipients, so an error would make a queue or a failover
// send the email to them again.
func TestSomeRecipientsInactive(t *testing.T) {
	s := newServer(t, http.StatusOK, `{"To":"to@example.com,old@example.com","MessageID":"b7bc2f4a-e38e-4336-af7d-e6c392c2f817","ErrorCode":0,"Message":"Message OK, but will not deliver to these inactive addresses: old@example.com"}`)
	var logs bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	defer slog.SetDefault(old)
	if err := transport(t, s).Send(t.Context(), message()); err != nil {
		t.Fatal(err)
	}
	if l := logs.String(); !strings.Contains(l, "level=WARN") || !strings.Contains(l, "inactive recipients") || strings.Contains(l, "@") {
		t.Errorf("log: %q", l)
	}
}

func TestAllRecipientsInactive(t *testing.T) {
	err := transport(t, newServer(t, 422, `{"ErrorCode":406,"Message":"inactive"}`)).Send(t.Context(), message())
	if !errors.Is(err, mail.ErrSuppressed) || !errors.Is(err, mail.ErrRejected) {
		t.Fatalf("got %v", err)
	}
}

func TestAPIErrors(t *testing.T) {
	tests := []struct {
		name   string
		status int
		body   string
		kind   error
		code   int
		detail string
	}{
		{"token", 401, `{"ErrorCode":10,"Message":"The Server Token you provided (` + token + `) is not valid."}`, mail.ErrUnauthorized, 10, "rejected the server token (401, code 10)"},
		{"token without a body", 401, ``, mail.ErrUnauthorized, 0, "rejected the server token (401)"},
		{"token code", 422, `{"ErrorCode":10,"Message":"Bad or missing API token."}`, mail.ErrUnauthorized, 10, "code 10"},
		{"rate limit", 429, `{"ErrorCode":429,"Message":"Rate limit exceeded"}`, mail.ErrRateLimited, 429, "rate limit"},
		{"invalid", 422, `{"ErrorCode":300,"Message":"Invalid 'To' address: 'ada.l+x@mail.example.com'."}`, mail.ErrRejected, 300, "Invalid 'To' address: '[address]'."},
		{"inactive recipient", 422, `{"ErrorCode":406,"Message":"Found inactive addresses: ada@example.com, bob@example.com."}`, mail.ErrRejected, 406, "Found inactive addresses: [address], [address]."},
		{"pending approval", 422, `{"ErrorCode":412,"Message":"While your account is pending approval, all recipient addresses must share the same domain as the 'From' address."}`, mail.ErrRejected, 412, "pending approval"},
		{"stream", 422, `{"ErrorCode":1235,"Message":"The stream provided does not exist on this server."}`, mail.ErrRejected, 1235, "does not exist"},
		{"too large", 413, ``, mail.ErrRejected, 0, "413"},
		{"control characters", 422, "{\"ErrorCode\":300,\"Message\":\"bad\\r\\nInjected: " + token + "\"}", mail.ErrRejected, 300, "bad  Injected: [redacted]"},
		{"request timeout", 408, ``, nil, 0, "408"},
		{"server error", 500, `<html>oops</html>`, nil, 0, "500"},
		{"unavailable", 503, `{"ErrorCode":100,"Message":"Maintenance"}`, nil, 100, "Maintenance"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := transport(t, newServer(t, tt.status, tt.body)).Send(t.Context(), message())
			if !errors.Is(err, mail.ErrDelivery) || errors.Is(err, mail.ErrInvalidMessage) {
				t.Fatalf("got %v", err)
			}
			for _, k := range []error{mail.ErrUnauthorized, mail.ErrRateLimited, mail.ErrRejected} {
				if errors.Is(err, k) != (k == tt.kind) {
					t.Errorf("errors.Is(%v) = %v", k, k != tt.kind)
				}
			}
			apiErr, ok := errors.AsType[*postmark.APIError](err)
			if !ok || apiErr.Status != tt.status || apiErr.Code != tt.code {
				t.Fatalf("APIError: %+v", apiErr)
			}
			if !strings.Contains(err.Error(), tt.detail) {
				t.Errorf("message %q does not contain %q", err, tt.detail)
			}
			if all := err.Error() + apiErr.Error(); strings.Contains(all, token) || strings.ContainsAny(all, "\r\n@") || strings.Contains(apiErr.Message, token) {
				t.Errorf("unsafe message: %q / %q", err, apiErr)
			}
		})
	}
}

func TestNetworkErrors(t *testing.T) {
	s := accepting(t)
	tr := transport(t, s)
	s.Close()
	hangs := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		<-r.Context().Done()
	}))
	defer hangs.Close()
	slow, err := postmark.NewTransport(token, postmark.WithBaseURL(hangs.URL))
	if err != nil {
		t.Fatal(err)
	}
	for name, tr := range map[string]*postmark.Transport{"refused": tr, "timeout": slow} {
		ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
		defer cancel()
		err := tr.Send(ctx, message())
		if !errors.Is(err, mail.ErrDelivery) || errors.Is(err, mail.ErrRejected) || strings.Contains(err.Error(), token) {
			t.Errorf("%s: %v", name, err)
		}
		if name == "timeout" && !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// A proxy that redirects to a login page must not look like a sent email.
func TestRedirectIsNotFollowed(t *testing.T) {
	requests := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		if r.URL.Path == "/email" {
			http.Redirect(w, r, "/login", http.StatusFound)
		}
	}))
	defer srv.Close()
	tr, err := postmark.NewTransport(token, postmark.WithBaseURL(srv.URL))
	if err != nil {
		t.Fatal(err)
	}
	if err := tr.Send(t.Context(), message()); !errors.Is(err, mail.ErrDelivery) || requests != 1 {
		t.Errorf("%v after %d requests", err, requests)
	}
}

func TestDriverURL(t *testing.T) {
	for _, tt := range []struct {
		url string
		ok  bool
	}{
		{"postmark://" + token, true},
		{"POSTMARK://" + token + "/", true},
		{"postmark://POSTMARK_API_TEST", true},
		{"postmark://" + token + "?stream=broadcast", true},
		{"postmark://" + token + "?stream=", false},
		{"postmark://" + token + "?stream=a&stream=b", false},
		{"postmark://" + token + "?region=eu", false},
		{"postmark://" + token + "?%zz", false},
		{"postmark://" + token + "@default", false},
		{"postmark://user:" + token + "@default", false},
		{"postmark://" + token + ":443", false},
		{"postmark://" + token + "/path", false},
		{"postmark://" + token + "#x", false},
		{"postmark://", false},
		{"postmark:" + token, false},
		{"smtp://" + token, false},
		{token, false},
		{"", false},
	} {
		t.Run(tt.url, func(t *testing.T) {
			verr := postmark.Driver.Validate(tt.url)
			tr, oerr := postmark.Driver.Open(tt.url)
			if (verr == nil) != tt.ok || (oerr == nil) != tt.ok || (tr != nil) != tt.ok {
				t.Fatalf("validate %v, open %v", verr, oerr)
			}
			for _, err := range []error{verr, oerr} {
				if err != nil && strings.Contains(err.Error(), "supersecret") {
					t.Fatalf("quoted secret: %v", err)
				}
			}
		})
	}
}

func FuzzURL(f *testing.F) {
	for _, s := range []string{"postmark://" + token, "postmark://" + token + "?stream=broadcast", "postmark://a:b@c/d?e#f", "postmark:x"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, rawURL string) {
		verr := postmark.Driver.Validate(rawURL)
		_, oerr := postmark.Driver.Open(rawURL)
		if (verr == nil) != (oerr == nil) {
			t.Fatalf("validate %v, open %v", verr, oerr)
		}
	})
}

func TestNewTransport(t *testing.T) {
	for _, tt := range []struct{ token, base string }{
		{"", postmark.DefaultBaseURL}, {"super secret", postmark.DefaultBaseURL}, {token, "ftp://example.com"}, {token, "https://u:p@example.com"}, {token, "https://example.com?x=1"},
	} {
		if _, err := postmark.NewTransport(tt.token, postmark.WithBaseURL(tt.base)); err == nil || tt.token != "" && strings.Contains(err.Error(), tt.token) {
			t.Errorf("%q %q: %v", tt.token, tt.base, err)
		}
	}
}

type user struct{ Name, Email string }

func (u user) MailAddress() mail.Address { return mail.NamedAddr(u.Name, u.Email) }

type orderShipped struct{ OrderID int }

func (orderShipped) Build(context.Context) (mail.Message, error) {
	return mail.Message{Subject: "Your order is on its way", Text: "Track it in your account."}, nil
}

// redirect sends the requests of the default client to a local server, so that the driver that
// MAIL_URL selects is tested as an app opens it.
type redirect struct{ to string }

func (r redirect) RoundTrip(req *http.Request) (*http.Response, error) {
	if got := req.URL.Scheme + "://" + req.URL.Host; got != postmark.DefaultBaseURL {
		return nil, errors.New("request to " + got)
	}
	req = req.Clone(req.Context())
	req.URL.Scheme, req.URL.Host = "http", r.to
	return (&http.Transport{DisableKeepAlives: true}).RoundTrip(req)
}

// MAIL_URL is the only variable that chooses the mailer, and the stream.
func TestApp(t *testing.T) {
	s := accepting(t)
	previous := http.DefaultTransport
	http.DefaultTransport = redirect{s.Listener.Addr().String()}
	defer func() { http.DefaultTransport = previous }()
	var cmd *core.Command[core.NoInput, core.NoOutput]
	app, err := origo.New(origo.Options[core.App]{
		Env: origo.NewEnv(map[string]string{
			"MAIL_URL":          "postmark://" + token,
			"MAIL_FROM_ADDRESS": "from@example.com",
			"MAIL_MAILERS":      "news",
			"MAIL_NEWS_URL":     "postmark://" + token + "?stream=broadcast",
		}),
		Configure: func(cfg *origo.Config, _ *origo.Env) {
			origo.Section[mail.Config](cfg).Drivers = []mail.Driver{postmark.Driver}
		},
		Register: func(a *core.App) {
			cmd = a.Command(func(ctx context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
				ada := user{"Ada", "ada@example.com"}
				if err := mail.To(ada).Send(ctx, orderShipped{OrderID: 42}); err != nil {
					return core.NoOutput{}, err
				}
				err := mail.To(ada).Use("news").Send(ctx, orderShipped{OrderID: 42})
				return core.NoOutput{}, err
			})
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = app.Close(t.Context()) }()
	if _, err := cmd.Call(t.Context(), core.NoInput{}); err != nil {
		t.Fatal(err)
	}
	got := s.all()
	if len(got) != 2 {
		t.Fatalf("%d requests", len(got))
	}
	for i, want := range []string{`"MessageStream":"outbound"`, `"MessageStream":"broadcast"`} {
		if body := string(got[i].body); !strings.Contains(body, want) || !strings.Contains(body, `"To":"Ada <ada@example.com>"`) {
			t.Errorf("body %s, want %s", body, want)
		}
	}
}

// ORIGO_TEST_POSTMARK_TOKEN=POSTMARK_API_TEST needs no account and sends nothing.
func TestLive(t *testing.T) {
	live := os.Getenv("ORIGO_TEST_POSTMARK_TOKEN")
	if live == "" {
		t.Skip("ORIGO_TEST_POSTMARK_TOKEN is not set")
	}
	tr, err := postmark.NewTransport(live)
	if err != nil {
		t.Fatal(err)
	}
	mailtest.Run(t, tr)
}
