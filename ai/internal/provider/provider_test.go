package provider

import (
	"context"
	"encoding/json/v2"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-origo/origo/ai"
	"github.com/go-origo/origo/core"
)

func TestParseURL(t *testing.T) {
	for _, tt := range []struct{ raw, scheme, address, key string }{
		{"x://K-1_a@default", "x", "https://x.test", "K-1_a"},
		{"https://K@proxy.test/v1/", "x", "https://proxy.test/v1", "K"},
		{"http://localhost:11434/v1", "", "http://localhost:11434/v1", ""},
	} {
		address, key, err := ParseURL(tt.raw, tt.scheme, "https://x.test")
		if err != nil || address != tt.address || key != tt.key {
			t.Errorf("ParseURL(%q) = %q, %q, %v", tt.raw, address, key, err)
		}
	}
	for _, raw := range []string{"", "K", "x://default", "x://K@other", "x://K:p@default", "y://K@default", "x://K@default?a=b", "x://K%0A@default", "://K"} {
		if _, _, err := ParseURL(raw, "x", ""); err == nil || strings.Contains(err.Error(), "K@o") {
			t.Errorf("ParseURL(%q) = %v", raw, err)
		}
	}
}

func collect(ctx context.Context, a API) (events []string, err error) {
	for data, e := range a.Stream(ctx, "/x", http.Header{"X-Key": {"k"}}, map[string]any{"b": 1, "a": 2}) {
		if e != nil {
			return events, e
		}
		events = append(events, string(data))
	}
	return events, nil
}

func serve(t *testing.T, status int, header map[string]string, body string) API {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		for k, v := range header {
			w.Header().Set(k, v)
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return API{Name: "Test", Base: srv.URL, Key: "sk-secret", NoCredit: []string{"insufficient_quota"}}
}

func TestStream(t *testing.T) {
	a := serve(t, 200, nil, ": comment\r\nevent: a\r\ndata: {\"n\":1}\r\n\r\ndata: {\ndata: \"n\":2}\n\ndata: [DONE]\n\ndata: {\"n\":3}")
	got, err := collect(t.Context(), a)
	if err != nil || !slices.Equal(got, []string{`{"n":1}`, "{\n \"n\":2}", `{"n":3}`}) {
		t.Errorf("events = %q, %v", got, err)
	}
	if _, err := collect(t.Context(), serve(t, 200, nil, "data: <html>\n\n")); !errors.Is(err, ai.ErrProvider) {
		t.Errorf("err = %v", err)
	}
}

func TestFailures(t *testing.T) {
	for name, tt := range map[string]struct {
		status int
		header map[string]string
		body   string
		kind   error
		wait   time.Duration
		text   string
	}{
		"key":        {401, nil, `{"error":{"type":"authentication_error","message":"bad sk-secret"}}`, ai.ErrUnauthorized, 0, "bad [key]"},
		"credit":     {429, nil, `{"error":{"code":"insufficient_quota","message":"pay"}}`, ai.ErrUnauthorized, 0, "pay"},
		"rate":       {429, map[string]string{"Retry-After": "7"}, `{}`, ai.ErrRateLimited, 7 * time.Second, "HTTP 429"},
		"model":      {404, nil, `{"error":"model not found"}`, ai.ErrRejected, 0, "model not found"},
		"redirect":   {302, map[string]string{"Location": "https://other.test"}, ``, ai.ErrRejected, 0, "HTTP 302"},
		"google key": {400, nil, `[{"error":{"code":400,"message":"bad sk-secret","details":[{"reason":"API_KEY_INVALID"}]}}]`, ai.ErrUnauthorized, 0, "bad [key]"},
		"google":     {400, nil, `[{"error":{"code":400,"message":"bad schema","details":[{"reason":"OTHER"}]}}]`, ai.ErrRejected, 0, "bad schema"},
		"empty list": {500, nil, `[]`, nil, 0, "HTTP 500"},
		"overloaded": {529, nil, `{"error":{"type":"overloaded_error","message":"Overloaded"}}`, nil, 0, "overloaded_error"},
		"html":       {502, nil, `<html>`, nil, 0, "HTTP 502"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := collect(t.Context(), serve(t, tt.status, tt.header, tt.body))
			e, ok := errors.AsType[*ai.Error](err)
			if !ok || !errors.Is(err, ai.ErrProvider) || e.Kind != tt.kind || e.Wait != tt.wait || !strings.Contains(err.Error(), tt.text) || strings.Contains(err.Error(), "sk-secret") {
				t.Errorf("err = %#v", err)
			}
		})
	}
}

func TestLost(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = http.NewResponseController(w).Flush()
		<-r.Context().Done()
	}))
	t.Cleanup(srv.Close)
	a := API{Name: "Test", Base: srv.URL}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	if _, err := collect(ctx, a); !errors.Is(err, ai.ErrProvider) || !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("after the timeout: %v", err)
	}
	ctx, cancel = context.WithCancel(t.Context())
	time.AfterFunc(20*time.Millisecond, cancel)
	if _, err := collect(ctx, a); !errors.Is(err, context.Canceled) || errors.Is(err, ai.ErrProvider) {
		t.Errorf("after cancel: %v", err)
	}
	srv.Close()
	if _, err := collect(t.Context(), a); !errors.Is(err, ai.ErrProvider) || strings.Contains(err.Error(), "/x") {
		t.Errorf("without a server: %v", err)
	}
}

func TestOutputSchema(t *testing.T) {
	low, n := 1.0, 5
	s := &core.Schema{
		Type: "object", Required: []string{"a", "b"},
		Properties: map[string]*core.Schema{
			"a": {Type: "integer", Minimum: &low, Description: "How urgent."},
			"b": {OneOf: []*core.Schema{{Ref: "#/$defs/C"}, {Type: "null"}}},
		},
		Defs: map[string]*core.Schema{"C": {Type: "object", Required: []string{"d"}, Properties: map[string]*core.Schema{"d": {Type: "string", MaxLength: &n}}}},
	}
	got, strict, err := OutputSchema(s)
	if err != nil || !strict {
		t.Fatalf("strict = %v, %v", strict, err)
	}
	data, err := json.Marshal(got, json.Deterministic(true))
	want := `{"$defs":{"C":{"additionalProperties":false,"properties":{"d":{"description":"(maxLength: 5)","type":"string"}},"required":["d"],"type":"object"}},` +
		`"additionalProperties":false,"properties":{"a":{"description":"How urgent. (minimum: 1)","type":"integer"},"b":{"anyOf":[{"$ref":"#/$defs/C"},{"type":"null"}]}},"required":["a","b"],"type":"object"}`
	if err != nil || string(data) != want {
		t.Errorf("schema =\n%s\nwant\n%s", data, want)
	}
	s.Required = []string{"a"}
	if _, strict, _ := OutputSchema(s); strict {
		t.Error("an optional field is not strict")
	}
	if _, strict, _ := OutputSchema(&core.Schema{Type: "object", AdditionalProperties: &core.Schema{Type: "string"}}); strict {
		t.Error("a map is not strict")
	}
	if _, strict, _ := OutputSchema(&core.Schema{Type: "object", Properties: map[string]*core.Schema{"a": {Description: "any"}}, Required: []string{"a"}}); strict {
		t.Error("a field with any value is not strict")
	}
}
