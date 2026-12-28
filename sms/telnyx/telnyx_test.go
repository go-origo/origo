package telnyx

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/go-origo/origo/sms"
	"github.com/go-origo/origo/sms/smstest"
)

const (
	key     = "KEY0123_hunter2"
	profile = "40017f8e-49bd-4f6a-a7a2-9c1b5d7a2f61"
)

// serve returns the transport of url with handler as Telnyx.
func serve(t *testing.T, url string, handler http.HandlerFunc) sms.Transport {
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
	return sms.Message{ID: "0198c0de-0000-7000-8000-000000000000", From: "+15555550100", To: "+15555550123", Text: "Your code is 913642 é"}
}

func accept(w http.ResponseWriter, _ *http.Request) {
	_, _ = io.WriteString(w, `{"data":{"record_type":"message","direction":"outbound","id":"b0c7e8cb-6227-4c74-9f32-c7f80c30934b","to":[{"status":"queued"}]}}`)
}

func TestContract(t *testing.T) {
	smstest.Run(t, serve(t, "telnyx://"+key+"@default", accept))
}

func TestRequest(t *testing.T) {
	for name, tt := range map[string]struct {
		url, from, body string
	}{
		"number":             {"telnyx://" + key + "@default", "+15555550100", `{"from":"+15555550100","to":"+15555550123","text":"Your code is 913642 é"}`},
		"profile":            {"telnyx://" + key + "@default?profile=" + profile, "", `{"to":"+15555550123","text":"Your code is 913642 é","messaging_profile_id":"` + profile + `"}`},
		"profile and sender": {"telnyx://" + key + "@default?profile=" + profile, "Acme", `{"from":"Acme","to":"+15555550123","text":"Your code is 913642 é","messaging_profile_id":"` + profile + `"}`},
	} {
		t.Run(name, func(t *testing.T) {
			requests := 0
			tr := serve(t, tt.url, func(w http.ResponseWriter, r *http.Request) {
				requests++
				body, _ := io.ReadAll(r.Body)
				if string(body) != tt.body {
					t.Errorf("body = %s\nwant   %s", body, tt.body)
				}
				if got := r.Method + " " + r.URL.String(); got != "POST /v2/messages" {
					t.Errorf("request = %s", got)
				}
				for field, want := range map[string]string{
					"Authorization": "Bearer " + key, "Content-Type": "application/json", "Idempotency-Key": message().ID,
				} {
					if got := r.Header.Get(field); got != want {
						t.Errorf("%s = %q, want %q", field, got, want)
					}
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
	tr := serve(t, "telnyx://"+key+"@default", func(http.ResponseWriter, *http.Request) { t.Error("a request without a sender") })
	m := message()
	m.From = ""
	if err := tr.Send(t.Context(), m); !errors.Is(err, sms.ErrMissingFrom) || !strings.Contains(err.Error(), "SMS_FROM") {
		t.Errorf("Send = %v", err)
	}
}

func TestErrors(t *testing.T) {
	kinds := []error{sms.ErrUnauthorized, sms.ErrRateLimited, sms.ErrRejected, sms.ErrUnconfirmed}
	for name, tt := range map[string]struct {
		status    int
		body      string
		kind      error // besides sms.ErrDelivery
		code      string
		permanent bool
		text      string
	}{
		"bad key":        {401, `{"errors":[{"code":"10009","title":"Authentication failed","detail":"` + key + `"}]}`, sms.ErrUnauthorized, "10009", true, "sms: Telnyx refused the credentials: HTTP 401, error 10009, see https://developers.telnyx.com/docs/overview/errors/10009"},
		"restricted key": {403, `{"errors":[{"code":"10010"}]}`, sms.ErrUnauthorized, "10010", true, "refused the credentials"},
		"opted out":      {400, `{"errors":[{"code":"40300","detail":"Messages cannot be sent to +15555550123"}]}`, sms.ErrRejected, "40300", true, "sms: Telnyx refused the message: HTTP 400, error 40300, see https://developers.telnyx.com/docs/overview/errors/40300"},
		"bad recipient":  {400, `{"errors":[{"code":"40310"}]}`, sms.ErrRejected, "40310", true, "sms: Telnyx refused the recipient: HTTP 400, error 40310"},
		"queue full":     {403, `{"errors":[{"code":"40318"}]}`, sms.ErrRateLimited, "40318", false, "sms: Telnyx limits the rate: HTTP 403, error 40318"},
		"key reused":     {422, `{"errors":[{"code":"10027"}]}`, sms.ErrRejected, "10027", true, "error 10027"},
		"in progress":    {409, `{"errors":[{"code":"10036"}]}`, nil, "10036", false, "sms: Telnyx failed: HTTP 409, error 10036"},
		"rate limit":     {429, `{"errors":[{"code":"10011"}]}`, sms.ErrRateLimited, "10011", false, "Telnyx limits the rate"},
		"not JSON":       {400, `+15555550123`, sms.ErrRejected, "", true, "sms: Telnyx refused the message: HTTP 400"},
		"code not one":   {400, `{"errors":[{"code":"+15555550123"}]}`, sms.ErrRejected, "", true, "sms: Telnyx refused the message: HTTP 400"},
		"timeout":        {408, ``, nil, "", false, "HTTP 408"},
		"down":           {503, `{"errors":[{"code":"10037"}]}`, nil, "10037", false, "sms: Telnyx failed: HTTP 503, error 10037"},
		"server error":   {500, `{"errors":[{"code":"10007"}]}`, nil, "10007", false, "sms: Telnyx failed: HTTP 500, error 10007"},
		"gateway":        {502, ``, nil, "", false, "sms: Telnyx failed: HTTP 502"},
		"slow gateway":   {504, ``, nil, "", false, "sms: Telnyx failed: HTTP 504"},
		"redirect":       {302, ``, nil, "", false, "HTTP 302"},
	} {
		t.Run(name, func(t *testing.T) {
			err := serve(t, "telnyx://"+key+"@default", func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Location", "/elsewhere")
				w.WriteHeader(tt.status)
				_, _ = io.WriteString(w, tt.body)
			}).Send(t.Context(), message())
			e, ok := errors.AsType[*sms.Error](err)
			if !ok || !errors.Is(err, sms.ErrDelivery) || e.Code != tt.code || e.Permanent() != tt.permanent {
				t.Fatalf("Send = %#v", err)
			}
			if errors.Is(err, sms.ErrInvalidNumber) != (tt.code == "40310") {
				t.Errorf("errors.Is(ErrInvalidNumber) = %v", tt.code != "40310")
			}
			for _, kind := range kinds {
				if errors.Is(err, kind) != (kind == tt.kind) {
					t.Errorf("errors.Is(%v) = %v", kind, kind != tt.kind)
				}
			}
			if text := err.Error(); !strings.Contains(text, tt.text) || strings.Contains(text, "555") || strings.Contains(text, key) {
				t.Errorf("text = %q, want %q", text, tt.text)
			}
		})
	}
}

// Telnyx knows the key of a request whose answer was lost, so it can be sent again.
func TestTimeoutIsNotPermanent(t *testing.T) {
	release := make(chan struct{})
	tr := serve(t, "telnyx://"+key+"@default", func(_ http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		<-release
	})
	defer close(release)
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	err := tr.Send(ctx, message())
	e, ok := errors.AsType[*sms.Error](err)
	if !ok || !errors.Is(err, context.DeadlineExceeded) || e.Permanent() {
		t.Errorf("Send = %v, want a timeout to retry", err)
	}
}

func TestURL(t *testing.T) {
	for url, want := range map[string]string{ // of the error, "" for none
		"telnyx://KEY@default":                    "",
		"telnyx://KEY%2F1@default/":               "",
		"telnyx://KEY@default?profile=" + profile: "",
		"":                                                "use telnyx://KEY@default",
		"telnyx://hunter2":                                "use telnyx://KEY@default",
		"telnyx://hunter2@api.telnyx.com":                 "use telnyx://KEY@default",
		"https://hunter2@default":                         "use telnyx://KEY@default",
		"telnyx://hunter2%zz@default":                     "use telnyx://KEY@default",
		"telnyx://@default":                               "key in the URL is empty",
		"telnyx://hunter2%20@default":                     "malformed",
		"telnyx://hunter2:hunter2@default":                "takes only the key",
		"telnyx://hunter2@default/hunter2":                "takes only the key",
		"telnyx://hunter2@default#hunter2":                "takes only the key",
		"telnyx://hunter2@default?profile=hunter2":        "a UUID",
		"telnyx://hunter2@default?profile=":               "a UUID",
		"telnyx://hunter2@default?prefile=hunter2":        "no other parameter",
		"telnyx://hunter2@default?profile=a&from=hunter2": "no other parameter",
		"telnyx://hunter2@default?profile=%zz":            "no other parameter",
	} {
		err := Driver.Validate(url)
		_, openErr := Driver.Open(url)
		if (err == nil) != (want == "") || (openErr == nil) != (err == nil) {
			t.Errorf("%q: Validate = %v, Open = %v, want %q", url, err, openErr, want)
		} else if err != nil && (!strings.Contains(err.Error(), want) || strings.Contains(err.Error(), "hunter2")) {
			t.Errorf("%q: %v, want %q without the key", url, err, want)
		}
	}
}

func FuzzURL(f *testing.F) {
	f.Add("telnyx://KEY@default?profile=" + profile)
	f.Add("telnyx://KEY%2F1@default/")
	f.Fuzz(func(t *testing.T, url string) {
		tr, err := parse(url)
		if err == nil && (tr.key == "" || strings.ContainsAny(tr.key, " \r\n")) {
			t.Errorf("parse(%q) has the key %q", url, tr.key)
		}
	})
}

// The number is not one, so the real API refuses the message and nothing is sent or charged.
func TestLive(t *testing.T) {
	url := os.Getenv("ORIGO_TEST_TELNYX_URL")
	if url == "" {
		t.Skip("ORIGO_TEST_TELNYX_URL is not set")
	}
	tr, err := Driver.Open(url)
	if err != nil {
		t.Fatal(err)
	}
	m := message()
	m.To = "+10000000000"
	if err := tr.Send(t.Context(), m); !errors.Is(err, sms.ErrRejected) {
		t.Errorf("Send to a number that does not exist = %v, want ErrRejected", err)
	}
}
