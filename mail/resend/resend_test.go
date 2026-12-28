package resend_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/mail"
	"github.com/go-origo/origo/mail/mailtest"
	"github.com/go-origo/origo/mail/resend"
)

const apiKey = "re_supersecret_123"

type request struct {
	method, path, auth, contentType, idempotency string
	body                                         map[string]any
}

// server is a fake Resend API recording requests and answering with respond.
type server struct {
	*httptest.Server
	mu       sync.Mutex
	requests []request
	respond  func(w http.ResponseWriter)
}

func newServer(t *testing.T, respond func(w http.ResponseWriter)) *server {
	t.Helper()
	s := &server{respond: respond}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		if err := json.Unmarshal(raw, &body); err != nil {
			t.Errorf("request body is not JSON: %v", err)
		}
		s.mu.Lock()
		s.requests = append(s.requests, request{r.Method, r.URL.Path, r.Header.Get("Authorization"), r.Header.Get("Content-Type"), r.Header.Get("Idempotency-Key"), body})
		s.mu.Unlock()
		if s.respond != nil {
			s.respond(w)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"49a3999c-0ce1-4ea6-ab68-afcd6dc2e794"}`)
	}))
	t.Cleanup(s.Close)
	return s
}

func (s *server) last(t *testing.T) request {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.requests) == 0 {
		t.Fatal("no request")
	}
	return s.requests[len(s.requests)-1]
}

func transport(t *testing.T, s *server) *resend.Transport {
	t.Helper()
	tr, err := resend.NewTransport(apiKey, resend.WithBaseURL(s.URL+"/"), resend.WithHTTPClient(s.Client()))
	if err != nil {
		t.Fatal(err)
	}
	return tr
}

func message() mail.Message {
	return mail.Message{From: mail.NamedAddr("Acme", "from@example.com"), To: []mail.Address{mail.Addr("to@example.com")}, Subject: "Hello", Text: "hi"}
}

func TestContract(t *testing.T) {
	mailtest.Run(t, transport(t, newServer(t, nil)))
}

func TestPayload(t *testing.T) {
	tests := []struct {
		name string
		edit func(*mail.Message)
		want map[string]any
		omit []string
	}{
		{"minimal", func(*mail.Message) {}, map[string]any{"from": "Acme <from@example.com>", "to": []any{"to@example.com"}, "subject": "Hello", "text": "hi"}, []string{"html", "cc", "bcc", "reply_to", "headers", "attachments", "tags"}},
		{"recipients", func(m *mail.Message) {
			m.To = append(m.To, mail.NamedAddr("Zoë, Q.", "z@example.com"))
			m.Cc = []mail.Address{mail.Addr("cc@example.com")}
			m.Bcc = []mail.Address{mail.Addr("bcc@example.com")}
			m.ReplyTo = []mail.Address{mail.NamedAddr(`Say "hi"`, "reply@example.com")}
		}, map[string]any{
			"to":       []any{"to@example.com", `"Zoë, Q." <z@example.com>`},
			"cc":       []any{"cc@example.com"},
			"bcc":      []any{"bcc@example.com"},
			"reply_to": []any{`"Say \"hi\"" <reply@example.com>`},
		}, nil},
		{"html only", func(m *mail.Message) { m.Text = ""; m.HTML = "<p>hi</p>" }, map[string]any{"html": "<p>hi</p>"}, []string{"text"}},
		{"headers", func(m *mail.Message) { m.Headers = map[string]string{"X-Entity-Ref-ID": "42"} }, map[string]any{"headers": map[string]any{"X-Entity-Ref-ID": "42"}}, nil},
		{"tags", func(m *mail.Message) {
			m.Metadata = map[string]string{"user_id": "42", "category": "welcome"}
			m.Tags = []string{"onboarding", "category"}
		}, map[string]any{"tags": []any{
			map[string]any{"name": "category", "value": "welcome"},
			map[string]any{"name": "user_id", "value": "42"},
			map[string]any{"name": "onboarding", "value": "true"},
		}}, nil},
		{"attachments", func(m *mail.Message) {
			m.HTML = `<img src="cid:logo">`
			m.Attachments = []mail.Attachment{
				mail.AttachBytes("invoice.pdf", "application/pdf", []byte("%PDF")),
				{Filename: "logo.png", ContentType: "image/png", Data: []byte{0x89, 'P'}, Inline: true, ContentID: "<logo>"},
				{Filename: "notes.txt", Data: []byte("n")},
			}
		}, map[string]any{"attachments": []any{
			map[string]any{"filename": "invoice.pdf", "content": base64.StdEncoding.EncodeToString([]byte("%PDF")), "content_type": "application/pdf"},
			map[string]any{"filename": "logo.png", "content": base64.StdEncoding.EncodeToString([]byte{0x89, 'P'}), "content_type": "image/png", "content_id": "logo"},
			map[string]any{"filename": "notes.txt", "content": "bg=="},
		}}, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newServer(t, nil)
			m := message()
			tt.edit(&m)
			if err := transport(t, s).Send(t.Context(), m); err != nil {
				t.Fatal(err)
			}
			r := s.last(t)
			if r.method != http.MethodPost || r.path != "/emails" || r.auth != "Bearer "+apiKey || r.contentType != "application/json" || r.idempotency != "" {
				t.Fatalf("request: %+v", r)
			}
			for k, v := range tt.want {
				got, _ := json.Marshal(r.body[k], json.Deterministic(true))
				want, _ := json.Marshal(v, json.Deterministic(true))
				if !bytes.Equal(got, want) {
					t.Errorf("%s = %s, want %s", k, got, want)
				}
			}
			for _, k := range tt.omit {
				if _, ok := r.body[k]; ok {
					t.Errorf("%s should be omitted: %v", k, r.body[k])
				}
			}
		})
	}
}

// unsupportedMessages are valid messages that only Resend refuses.
var unsupportedMessages = []struct {
	name string
	edit func(*mail.Message)
}{
	{"no To", func(m *mail.Message) { m.To = nil; m.Bcc = []mail.Address{mail.Addr("b@example.com")} }},
	{"too many To", func(m *mail.Message) {
		m.To = make([]mail.Address, 51)
		for i := range m.To {
			m.To[i] = mail.Addr("to@example.com")
		}
	}},
	{"tag chars", func(m *mail.Message) { m.Tags = []string{"has space"} }},
	{"metadata value", func(m *mail.Message) { m.Metadata = map[string]string{"k": "a.b"} }},
	{"long tag", func(m *mail.Message) { m.Tags = []string{strings.Repeat("a", 257)} }},
}

func TestUnsupportedMessages(t *testing.T) {
	for _, tt := range unsupportedMessages {
		t.Run(tt.name, func(t *testing.T) {
			s := newServer(t, nil)
			m := message()
			tt.edit(&m)
			err := transport(t, s).Send(t.Context(), m)
			if !errors.Is(err, mail.ErrDelivery) || !errors.Is(err, mail.ErrRejected) || errors.Is(err, mail.ErrInvalidMessage) {
				t.Fatalf("got %v", err)
			}
			if len(s.requests) != 0 {
				t.Fatal("unsupported message was sent")
			}
		})
	}
}

// A message only Resend refuses still reaches the next failover mailer.
func TestFailoverUnsupported(t *testing.T) {
	for _, tt := range unsupportedMessages {
		t.Run(tt.name, func(t *testing.T) {
			s := newServer(t, nil)
			backup := mailtest.New()
			m := message()
			tt.edit(&m)
			if err := sendFailover(t, transport(t, s), backup, m); err != nil {
				t.Fatal(err)
			}
			if len(s.requests) != 0 || len(backup.Messages()) != 1 {
				t.Fatalf("%d Resend requests, %d backup messages", len(s.requests), len(backup.Messages()))
			}
		})
	}
}

// A 409 idempotency conflict never fails over: the send holding the key may
// still deliver, and the backup would deliver a duplicate.
func TestFailoverIdempotencyConflict(t *testing.T) {
	for _, name := range []string{"concurrent_idempotent_requests", "invalid_idempotent_request"} {
		t.Run(name, func(t *testing.T) {
			s := newServer(t, func(w http.ResponseWriter) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusConflict)
				_, _ = io.WriteString(w, `{"statusCode":409,"name":"`+name+`","message":"conflict"}`)
			})
			backup := mailtest.New()
			err := sendFailover(t, transport(t, s), backup, message())
			if !errors.Is(err, mail.ErrIdempotencyConflict) || len(s.requests) != 1 || len(backup.Messages()) != 0 {
				t.Fatalf("err %v, %d Resend requests, %d backup messages", err, len(s.requests), len(backup.Messages()))
			}
		})
	}
}

func sendFailover(t *testing.T, primary, backup mail.Transport, m mail.Message) error {
	t.Helper()
	var cmd *core.Command[core.NoInput, core.NoOutput]
	var sendErr error
	app, err := origo.New(origo.Options[core.App]{
		Configure: func(cfg *origo.Config, _ *origo.Env) {
			c := origo.Section[mail.Config](cfg)
			c.Driver = mail.Failover
			c.Failover = []string{"api", "backup"}
			c.Mailers = map[string]mail.MailerConfig{"api": {Transport: primary}, "backup": {Transport: backup}}
		},
		Routes: func(a *core.App) {
			cmd = a.Command(func(ctx context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
				sendErr = mail.Send(ctx, m)
				return core.NoOutput{}, nil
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
	return sendErr
}

func TestIdempotencyKey(t *testing.T) {
	s := newServer(t, nil)
	tr := transport(t, s)
	if err := tr.Send(resend.WithIdempotencyKey(t.Context(), "welcome/42"), message()); err != nil {
		t.Fatal(err)
	}
	if got := s.last(t).idempotency; got != "welcome/42" {
		t.Fatalf("Idempotency-Key = %q", got)
	}
	for _, key := range []string{strings.Repeat("k", 257), "a\nb"} {
		if err := tr.Send(resend.WithIdempotencyKey(t.Context(), key), message()); !errors.Is(err, mail.ErrInvalidMessage) {
			t.Fatalf("key %q: %v", key, err)
		}
	}
}

// A message has one key for all its attempts, unless the caller gives its own.
func TestIdempotencyKeyOfTheMessage(t *testing.T) {
	s := newServer(t, nil)
	tr := transport(t, s)
	m := message()
	m.ID = "0198c0de-0000-7000-8000-000000000000"
	for range 2 {
		if err := tr.Send(t.Context(), m); err != nil {
			t.Fatal(err)
		}
		if got := s.last(t).idempotency; got != m.ID {
			t.Fatalf("Idempotency-Key = %q, want %q", got, m.ID)
		}
	}
	if err := tr.Send(resend.WithIdempotencyKey(t.Context(), "mine"), m); err != nil {
		t.Fatal(err)
	}
	if got := s.last(t).idempotency; got != "mine" {
		t.Fatalf("Idempotency-Key = %q, want mine", got)
	}
}

func TestAPIErrors(t *testing.T) {
	tests := []struct {
		name       string
		status     int
		body       string
		retryAfter string
		kind       error
		apiName    string
		detail     string
		retry      time.Duration
	}{
		{"missing key", 401, `{"statusCode":401,"name":"missing_api_key","message":"Missing API key in the authorization header"}`, "", mail.ErrUnauthorized, "missing_api_key", "rejected the API key", 0},
		{"invalid key", 403, `{"statusCode":403,"name":"invalid_api_key","message":"API key ` + apiKey + ` is invalid"}`, "", mail.ErrUnauthorized, "invalid_api_key", "rejected the API key", 0},
		{"restricted key", 401, `{"name":"restricted_api_key","message":"This API key is restricted to only send emails"}`, "", mail.ErrUnauthorized, "restricted_api_key", "rejected the API key", 0},
		{"unverified domain", 403, `{"statusCode":403,"name":"validation_error","message":"The example.com domain is not verified."}`, "", mail.ErrRejected, "validation_error", "domain is not verified", 0},
		{"validation", 422, `{"statusCode":422,"name":"invalid_attachment","message":"Attachment must have either a content or path."}`, "", mail.ErrRejected, "invalid_attachment", "content or path", 0},
		{"rate limit", 429, `{"statusCode":429,"name":"rate_limit_exceeded","message":"Too many requests."}`, "2", mail.ErrRateLimited, "rate_limit_exceeded", "rate limit", 2 * time.Second},
		{"daily quota", 429, `{"statusCode":429,"name":"daily_quota_exceeded","message":"You have reached your daily email sending quota."}`, "", mail.ErrRateLimited, "daily_quota_exceeded", "quota", 0},
		{"429 without body", 429, `not json`, "1", mail.ErrRateLimited, "", "429", time.Second},
		{"huge Retry-After", 429, `{"name":"rate_limit_exceeded"}`, "10000000000", mail.ErrRateLimited, "rate_limit_exceeded", "rate limit", 24 * time.Hour},
		{"Retry-After past uint64", 429, `{"name":"rate_limit_exceeded"}`, "99999999999999999999999", mail.ErrRateLimited, "rate_limit_exceeded", "rate limit", 24 * time.Hour},
		{"negative Retry-After", 429, `{"name":"rate_limit_exceeded"}`, "-5", mail.ErrRateLimited, "rate_limit_exceeded", "rate limit", 0},
		{"idempotency in progress", 409, `{"statusCode":409,"name":"concurrent_idempotent_requests","message":"There is another request in progress with the same idempotency key."}`, "", mail.ErrIdempotencyConflict, "concurrent_idempotent_requests", "idempotency key conflict", 0},
		{"idempotency key reused", 409, `{"statusCode":409,"name":"invalid_idempotent_request","message":"This idempotency key has been used with this HTTP method and endpoint within the last 24 hours, but the request body was modified."}`, "", mail.ErrIdempotencyConflict, "invalid_idempotent_request", "idempotency key conflict", 0},
		{"server error", 500, `{"statusCode":500,"name":"application_error","message":"An unexpected error occurred."}`, "", nil, "application_error", "unexpected error", 0},
		{"address", 422, `{"name":"validation_error","message":"Invalid to field: Ada <ada.l+x@mail.example.com>, bob@example.com."}`, "", mail.ErrRejected, "validation_error", "Invalid to field: Ada <[address]>, [address].", 0},
		{"request timeout", 408, ``, "", nil, "", "408", 0},
		{"another conflict", 409, ``, "", nil, "", "409", 0},
		{"unavailable", 503, ``, "", nil, "", "503", 0},
		{"control chars", 400, "{\"name\":\"validation_error\",\"message\":\"bad\\r\\nInjected: header\"}", "", mail.ErrRejected, "validation_error", "bad  Injected: header", 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newServer(t, func(w http.ResponseWriter) {
				if tt.retryAfter != "" {
					w.Header().Set("Retry-After", tt.retryAfter)
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tt.status)
				_, _ = io.WriteString(w, tt.body)
			})
			err := transport(t, s).Send(t.Context(), message())
			if !errors.Is(err, mail.ErrDelivery) {
				t.Fatalf("not ErrDelivery: %v", err)
			}
			for _, k := range []error{mail.ErrUnauthorized, mail.ErrRateLimited, mail.ErrRejected, mail.ErrIdempotencyConflict} {
				if errors.Is(err, k) != (k == tt.kind) {
					t.Errorf("errors.Is(%v) = %v", k, k != tt.kind)
				}
			}
			if errors.Is(err, mail.ErrInvalidMessage) {
				t.Error("provider errors must not stop failover as ErrInvalidMessage")
			}
			apiErr, ok := errors.AsType[*resend.APIError](err)
			if !ok || apiErr.StatusCode != tt.status || apiErr.Name != tt.apiName || apiErr.RetryAfter != tt.retry {
				t.Fatalf("APIError: %+v", apiErr)
			}
			if e, ok := errors.AsType[*mail.Error](err); !ok || e.RetryAfter() != tt.retry {
				t.Errorf("RetryAfter of %v, want %s", err, tt.retry)
			}
			msg := err.Error()
			if !strings.Contains(msg, tt.detail) {
				t.Errorf("message %q does not contain %q", msg, tt.detail)
			}
			if strings.Contains(msg, apiKey) || strings.Contains(apiErr.Error(), apiKey) || strings.ContainsAny(msg+apiErr.Error(), "\r\n@") {
				t.Errorf("unsafe message: %q / %q", msg, apiErr.Error())
			}
		})
	}
}

func TestCancellation(t *testing.T) {
	block := make(chan struct{})
	s := newServer(t, func(http.ResponseWriter) { <-block })
	defer close(block)
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	err := transport(t, s).Send(ctx, message())
	if !errors.Is(err, context.DeadlineExceeded) || !errors.Is(err, mail.ErrDelivery) {
		t.Fatalf("got %v", err)
	}
	if strings.Contains(err.Error(), apiKey) {
		t.Fatal(err)
	}
}

func TestNewTransport(t *testing.T) {
	tests := []struct {
		name, key, base string
	}{
		{"empty key", "", ""},
		{"key with space", "re_ x", ""},
		{"base scheme", apiKey, "ftp://example.com"},
		{"base query", apiKey, "https://example.com?x=1"},
		{"base userinfo", apiKey, "https://u:p@example.com"},
		{"base host", apiKey, "https://"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var opts []resend.Option
			if tt.base != "" {
				opts = append(opts, resend.WithBaseURL(tt.base))
			}
			_, err := resend.NewTransport(tt.key, opts...)
			if err == nil {
				t.Fatal("accepted")
			}
			if tt.key != "" && strings.Contains(err.Error(), tt.key) {
				t.Fatalf("quoted key: %v", err)
			}
		})
	}
}

func TestDriverURL(t *testing.T) {
	tests := []struct {
		url string
		ok  bool
	}{
		{"resend://" + apiKey + "@default", true},
		{"resend://" + apiKey + "@", true},
		{"RESEND://" + apiKey + "@default/", true},
		{"resend://" + apiKey, true},
		{"resend://" + apiKey + "/", true},
		{"resend://" + apiKey + ":443", false},
		{"resend://" + apiKey + "?region=eu", false},
		{apiKey, false},
		{"", false},
		{"resend://default", false},
		{"resend://" + apiKey + ":pw@default", false},
		{"resend://" + apiKey + "@api.example.com", false},
		{"resend://" + apiKey + "@default?region=eu", false},
		{"resend://" + apiKey + "@default/path", false},
		{"smtp://" + apiKey + "@default", false},
		{"resend:" + apiKey, false},
		{"resend://%zz@default", false},
	}
	for _, tt := range tests {
		t.Run(tt.url, func(t *testing.T) {
			verr := resend.Driver.Validate(tt.url)
			tr, oerr := resend.Driver.Open(tt.url)
			if (verr == nil) != tt.ok || (oerr == nil) != tt.ok {
				t.Fatalf("validate %v, open %v", verr, oerr)
			}
			for _, err := range []error{verr, oerr} {
				if err != nil && (strings.Contains(err.Error(), apiKey) || strings.Contains(err.Error(), "supersecret")) {
					t.Fatalf("quoted secret: %v", err)
				}
			}
			if tt.ok && tr == nil {
				t.Fatal("nil transport")
			}
		})
	}
}

func TestApp(t *testing.T) {
	s := newServer(t, nil)
	var cmd *core.Command[core.NoInput, core.NoOutput]
	app, err := origo.New(origo.Options[core.App]{
		Env: origo.NewEnv(map[string]string{"MAIL_DRIVER": "resend", "MAIL_URL": "resend://" + apiKey + "@default", "MAIL_FROM_ADDRESS": "from@example.com", "MAIL_FROM_NAME": "Acme"}),
		Configure: func(cfg *origo.Config, _ *origo.Env) {
			c := origo.Section[mail.Config](cfg)
			c.Drivers = []mail.Driver{resend.Driver}
			tr := transport(t, s)
			c.Mailers = map[string]mail.MailerConfig{"api": {Transport: tr}}
		},
		Routes: func(a *core.App) {
			cmd = a.Command(func(ctx context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
				if err := mail.To(mail.Addr("ada@example.com")).Use("api").Send(ctx, mail.Message{Subject: "Hi", Text: "Welcome"}); err != nil {
					t.Error(err)
				}
				return core.NoOutput{}, nil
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
	if r := s.last(t); r.body["from"] != "Acme <from@example.com>" {
		t.Fatalf("from = %v", r.body["from"])
	}
}

func TestEnvCheck(t *testing.T) {
	for _, tc := range []struct {
		url  string
		code int
		want string
	}{
		{"resend://" + apiKey + "@default", 0, ""},
		{"resend://" + apiKey + "@api.example.com", 1, `host must be "default"`},
		{"resend://default", 1, "no API key"},
	} {
		var out, errOut bytes.Buffer
		_, code := origo.Builtin(origo.Options[core.App]{
			Env: origo.NewEnv(map[string]string{"MAIL_DRIVER": "resend", "MAIL_URL": tc.url}),
			Configure: func(cfg *origo.Config, _ *origo.Env) {
				origo.Section[mail.Config](cfg).Drivers = []mail.Driver{resend.Driver}
			},
		}, []string{"env:check", "--example", ""}, &out, &errOut)
		all := out.String() + errOut.String()
		if code != tc.code || !strings.Contains(all, tc.want) || strings.Contains(all, apiKey) {
			t.Errorf("%s: code %d: %s", tc.url, code, all)
		}
	}
}

// MAIL_DRIVER=resend without registering resend.Driver in Go.
func TestUnregisteredDriver(t *testing.T) {
	_, err := origo.New(origo.Options[core.App]{
		Env:       origo.NewEnv(map[string]string{"MAIL_DRIVER": "resend", "MAIL_URL": "resend://re_x@default"}),
		Configure: func(cfg *origo.Config, _ *origo.Env) { origo.Section[mail.Config](cfg) },
	})
	if err == nil {
		t.Fatal("started")
	}
	t.Logf("error: %v", err)
	if !strings.Contains(err.Error(), "available: log, smtp, failover") || !strings.Contains(err.Error(), "mail.Config.Drivers") {
		t.Error("the error does not say the driver must be added to mail.Config.Drivers")
	}
}

// Same message, same idempotency key: the body must be the same.
func TestIdempotentBodyIsStable(t *testing.T) {
	bodies := map[string]int{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		bodies[string(b)]++
		_, _ = io.WriteString(w, `{"id":"1"}`)
	}))
	defer srv.Close()
	tr, err := resend.NewTransport(apiKey, resend.WithBaseURL(srv.URL))
	if err != nil {
		t.Fatal(err)
	}
	m := message()
	m.Headers = map[string]string{"X-A": "1", "X-B": "2", "X-C": "3"}
	for range 50 {
		if err := tr.Send(resend.WithIdempotencyKey(t.Context(), "welcome/1"), m); err != nil {
			t.Fatal(err)
		}
	}
	if len(bodies) != 1 {
		for b, n := range bodies {
			t.Logf("%2dx %s", n, b[strings.Index(b, `"headers"`):])
		}
		t.Errorf("50 identical sends produced %d different bodies", len(bodies))
	}
}

// A proxy redirecting to a login page must not look like a sent email.
func TestRedirectIsNotFollowed(t *testing.T) {
	var log []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		log = append(log, r.Method+" "+r.URL.Path)
		if r.URL.Path == "/emails" {
			http.Redirect(w, r, "/login", http.StatusFound)
			return
		}
		_, _ = io.WriteString(w, "<html>please log in</html>")
	}))
	defer srv.Close()
	tr, err := resend.NewTransport(apiKey, resend.WithBaseURL(srv.URL))
	if err != nil {
		t.Fatal(err)
	}
	err = tr.Send(t.Context(), message())
	t.Logf("requests: %v, Send error: %v", log, err)
	if err == nil {
		t.Error("Send reported success, but no email was accepted")
	}
}
