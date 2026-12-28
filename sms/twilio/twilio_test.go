package twilio

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-origo/origo/sms"
	"github.com/go-origo/origo/sms/smstest"
)

const (
	hex      = "0123456789abcdefABCDEF0123456789"
	account  = "AC" + hex
	apiKey   = "SK" + hex
	service  = "MG" + hex
	tokenURL = "twilio://" + account + ":hunter2@default"
	keyURL   = "twilio://" + apiKey + ":hunter2@" + account
)

// serve returns the transport of url with handler as Twilio.
func serve(t *testing.T, url string, handler http.HandlerFunc) *transport {
	t.Helper()
	s := httptest.NewServer(handler)
	t.Cleanup(s.Close)
	tr, err := parse(url)
	if err != nil {
		t.Fatal(err)
	}
	tr.base = s.URL
	return tr
}

func message() sms.Message {
	return sms.Message{ID: "0198c0de-0000-7000-8000-000000000000", From: "+15555550100", To: "+15555550123", Text: "Code 913642 & é"}
}

func accept(w http.ResponseWriter, _ *http.Request) {
	w.WriteHeader(http.StatusCreated)
	_, _ = io.WriteString(w, `{"sid":"SMaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","direction":"outbound-api","status":"queued","error_code":null}`)
}

func TestContract(t *testing.T) { smstest.Run(t, serve(t, tokenURL, accept)) }

func TestRequest(t *testing.T) {
	for name, tt := range map[string]struct {
		url, user, from, body string
	}{
		"auth token":         {tokenURL, account, "+15555550100", "Body=Code+913642+%26+%C3%A9&From=%2B15555550100&To=%2B15555550123"},
		"API key":            {keyURL, apiKey, "Acme", "Body=Code+913642+%26+%C3%A9&From=Acme&To=%2B15555550123"},
		"messaging service":  {tokenURL + "?messaging_service=" + service, account, "", "Body=Code+913642+%26+%C3%A9&MessagingServiceSid=" + service + "&To=%2B15555550123"},
		"service and sender": {keyURL + "?messaging_service=" + service, apiKey, "12345", "Body=Code+913642+%26+%C3%A9&From=12345&MessagingServiceSid=" + service + "&To=%2B15555550123"},
	} {
		t.Run(name, func(t *testing.T) {
			requests := 0
			tr := serve(t, tt.url, func(w http.ResponseWriter, r *http.Request) {
				requests++
				body, _ := io.ReadAll(r.Body)
				if string(body) != tt.body {
					t.Errorf("body = %s\nwant   %s", body, tt.body)
				}
				if got := r.Method + " " + r.URL.String(); got != "POST /2010-04-01/Accounts/"+account+"/Messages.json" {
					t.Errorf("request = %s", got)
				}
				if user, password, _ := r.BasicAuth(); user != tt.user || password != "hunter2" {
					t.Errorf("credentials = %q, %q", user, password)
				}
				if got := r.Header.Get("Content-Type"); got != "application/x-www-form-urlencoded" {
					t.Errorf("Content-Type = %q", got)
				}
				accept(w, r)
			})
			m := message()
			m.From = tt.from
			if err := tr.Send(t.Context(), m); err != nil || requests != 1 {
				t.Errorf("Send = %v after %d requests", err, requests)
			}
		})
	}
}

func TestNoSender(t *testing.T) {
	tr := serve(t, tokenURL, func(http.ResponseWriter, *http.Request) { t.Error("a request without a sender") })
	m := message()
	m.From = ""
	if err := tr.Send(t.Context(), m); !errors.Is(err, sms.ErrMissingFrom) || !strings.Contains(err.Error(), "SMS_FROM") {
		t.Errorf("Send = %v", err)
	}
}

// check fails unless err is an sms.ErrDelivery of just kind, without secrets.
func check(t *testing.T, err, kind error, permanent bool, text string) {
	t.Helper()
	e, ok := errors.AsType[*sms.Error](err)
	if !ok || !errors.Is(err, sms.ErrDelivery) || e.Permanent() != permanent {
		t.Fatalf("Send = %#v, want permanent %v", err, permanent)
	}
	for _, k := range []error{sms.ErrUnauthorized, sms.ErrRateLimited, sms.ErrRejected, sms.ErrUnconfirmed} {
		if errors.Is(err, k) != (k == kind) {
			t.Errorf("errors.Is(%v) = %v", k, k != kind)
		}
	}
	got := err.Error()
	if !strings.Contains(got, text) {
		t.Errorf("text = %q, want %q", got, text)
	}
	for _, secret := range []string{"555", "913642", "hunter2", hex} {
		if strings.Contains(got, secret) {
			t.Errorf("text = %q holds %q", got, secret)
		}
	}
}

func TestErrors(t *testing.T) {
	for name, tt := range map[string]struct {
		status    int
		body      string
		kind      error // besides sms.ErrDelivery
		permanent bool
		text      string
	}{
		"bad token":    {401, `{"code":20003,"message":"Authenticate","more_info":"https://www.twilio.com/docs/errors/20003","status":401}`, sms.ErrUnauthorized, true, "sms: Twilio refused the credentials: HTTP 401, error 20003, see https://www.twilio.com/docs/errors/20003"},
		"no rights":    {403, `{"code":20003}`, sms.ErrUnauthorized, true, "refused the credentials"},
		"bad number":   {400, `{"code":21211,"message":"The 'To' number +15555550123 is not a valid phone number."}`, sms.ErrRejected, true, "sms: Twilio refused the recipient: HTTP 400, error 21211, see https://www.twilio.com/docs/errors/21211"},
		"landline":     {400, `{"code":21614}`, sms.ErrRejected, true, "sms: Twilio refused the recipient: HTTP 400, error 21614"},
		"opted out":    {400, `{"code":21610}`, sms.ErrRejected, true, "sms: Twilio refused the message: HTTP 400, error 21610"},
		"queue full":   {400, `{"code":21611}`, sms.ErrRateLimited, false, "sms: Twilio limits the rate: HTTP 400, error 21611"},
		"no account":   {404, `{"code":20404,"message":"/Accounts/` + account + `/Messages.json was not found"}`, sms.ErrRejected, true, "HTTP 404, error 20404"},
		"text code":    {400, `{"code":"+15555550123"}`, sms.ErrRejected, true, "sms: Twilio refused the message: HTTP 400"},
		"not JSON":     {400, `<html>`, sms.ErrRejected, true, "sms: Twilio refused the message: HTTP 400"},
		"rate limit":   {429, `{"code":20429}`, sms.ErrRateLimited, false, "Twilio limits the rate: HTTP 429, error 20429"},
		"server error": {500, `{"code":20500}`, sms.ErrUnconfirmed, true, "sms: Twilio failed: HTTP 500, error 20500, see https://www.twilio.com/docs/errors/20500; the message may have been sent"},
		"proxy error":  {520, ``, sms.ErrUnconfirmed, true, "sms: Twilio failed: HTTP 520; the message may have been sent"},
		"down":         {503, ``, nil, false, "sms: Twilio failed: HTTP 503"},
		"gateway":      {502, ``, sms.ErrUnconfirmed, true, "sms: Twilio failed: HTTP 502; the message may have been sent"},
		"slow gateway": {504, ``, sms.ErrUnconfirmed, true, "sms: Twilio failed: HTTP 504; the message may have been sent"},
	} {
		t.Run(name, func(t *testing.T) {
			err := serve(t, tokenURL, func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tt.status)
				_, _ = io.WriteString(w, tt.body)
			}).Send(t.Context(), message())
			check(t, err, tt.kind, tt.permanent, tt.text)
			if got, want := errors.Is(err, sms.ErrInvalidNumber), strings.Contains(tt.text, "recipient"); got != want {
				t.Errorf("errors.Is(ErrInvalidNumber) = %v", got)
			}
		})
	}
}

func TestErrorCode(t *testing.T) {
	err := serve(t, tokenURL, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"code":21610}`)
	}).Send(t.Context(), message())
	if e, ok := errors.AsType[*sms.Error](err); !ok || e.Code != "21610" {
		t.Errorf("Send = %#v, want the code of an opt-out", err)
	}
}

// Without an answer Twilio may have accepted the message, and it has no idempotency key.
func TestLostAnswerIsPermanent(t *testing.T) {
	t.Run("timeout", func(t *testing.T) {
		release := make(chan struct{})
		tr := serve(t, tokenURL, func(_ http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			<-release
		})
		defer close(release)
		ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
		defer cancel()
		err := tr.Send(ctx, message())
		check(t, err, sms.ErrUnconfirmed, true, "sms: Twilio did not answer: context deadline exceeded; the message may have been sent")
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("Send = %v, want the timeout as its cause", err)
		}
	})
	t.Run("connection closed", func(t *testing.T) {
		var requests atomic.Int32
		tr := serve(t, tokenURL, func(_ http.ResponseWriter, r *http.Request) {
			requests.Add(1)
			_, _ = io.Copy(io.Discard, r.Body)
			panic(http.ErrAbortHandler)
		})
		check(t, tr.Send(t.Context(), message()), sms.ErrUnconfirmed, true, "the message may have been sent")
		if n := requests.Load(); n != 1 {
			t.Errorf("%d requests", n)
		}
	})
}

func TestUnsentRequestIsNotPermanent(t *testing.T) {
	t.Run("refused", func(t *testing.T) {
		tr := serve(t, tokenURL, accept)
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		tr.base = "http://" + l.Addr().String()
		_ = l.Close()
		check(t, tr.Send(t.Context(), message()), nil, false, "sms: Twilio did not answer: dial tcp")
	})
	t.Run("TLS", func(t *testing.T) {
		s := httptest.NewUnstartedServer(http.HandlerFunc(accept))
		s.StartTLS()
		defer s.Close()
		tr := serve(t, tokenURL, accept)
		tr.base = s.URL
		check(t, tr.Send(t.Context(), message()), nil, false, "certificate")
	})
}

func TestURL(t *testing.T) {
	for url, want := range map[string]string{ // of the error, "" for none
		tokenURL: "",
		keyURL:   "",
		keyURL + "/?messaging_service=" + service:     "",
		"twilio://" + account + ":hunter%2F2@default": "",
		"":                 "use twilio://ACCOUNT_SID:AUTH_TOKEN@default",
		"twilio://hunter2": "use twilio://ACCOUNT_SID:AUTH_TOKEN@default",
		"https://" + account + ":hunter2@default":           "use twilio://ACCOUNT_SID:AUTH_TOKEN@default",
		"twilio://" + account + ":hunter2%zz@default":       "use twilio://ACCOUNT_SID:AUTH_TOKEN@default",
		tokenURL + "/hunter2":                               "use twilio://ACCOUNT_SID:AUTH_TOKEN@default",
		"twilio://hunter2:hunter2@default":                  "before @default the URL needs an account SID",
		"twilio://" + apiKey + ":hunter2@default":           "before @default the URL needs an account SID",
		"twilio://" + account + ":hunter2@api.twilio.com":   "after the @ an account SID",
		"twilio://" + account + ":hunter2@" + account:       "needs an API key SID",
		"twilio://" + account + "@default":                  "has no auth token",
		"twilio://" + account + ":@default":                 "has no auth token",
		tokenURL + "?messaging_service=hunter2":             "must be MG",
		tokenURL + "?region=hunter2":                        "no other parameter",
		tokenURL + "?messaging_service=" + service + "&a=b": "no other parameter",
	} {
		err := Driver.Validate(url)
		_, openErr := Driver.Open(url)
		if (err == nil) != (want == "") || (openErr == nil) != (err == nil) {
			t.Errorf("%q: Validate = %v, Open = %v, want %q", url, err, openErr, want)
		} else if err != nil && (!strings.Contains(err.Error(), want) || strings.Contains(err.Error(), "hunter2") || strings.Contains(err.Error(), hex)) {
			t.Errorf("%q: %v, want %q without the credentials", url, err, want)
		}
	}
}

func FuzzURL(f *testing.F) {
	f.Add(tokenURL)
	f.Add(keyURL + "?messaging_service=" + service)
	f.Fuzz(func(t *testing.T, url string) {
		tr, err := parse(url)
		if err == nil && (!accountSID.MatchString(tr.account) || tr.password == "") {
			t.Errorf("parse(%q) has the account %q", url, tr.account)
		}
	})
}

// The number is one that Twilio's test credentials call invalid and that does not exist, so
// the real API refuses the message and nothing is sent or charged.
func TestLive(t *testing.T) {
	url := os.Getenv("ORIGO_TEST_TWILIO_URL")
	if url == "" {
		t.Skip("ORIGO_TEST_TWILIO_URL is not set")
	}
	tr, err := Driver.Open(url)
	if err != nil {
		t.Fatal(err)
	}
	m := message()
	m.From, m.To = "+15005550006", "+15005550001"
	if err := tr.Send(t.Context(), m); !errors.Is(err, sms.ErrRejected) {
		t.Errorf("Send to a number that does not exist = %v, want ErrRejected", err)
	}
}
