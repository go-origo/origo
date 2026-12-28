package webhook

import (
	"encoding/base64"
	"net/http"
	"strings"
	"testing"
	"time"

	standard "github.com/standard-webhooks/standard-webhooks/libraries/go"
)

var body = []byte(`{"type":"order.paid","timestamp":"2030-01-01T00:00:00Z","data":{"order_id":42}}`)

// The official library and this package accept what the other one signs.
func TestStandardWebhooks(t *testing.T) {
	secret, old := newSecret(), newSecret()
	if raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(secret, "whsec_")); err != nil || len(raw) != 32 || !strings.HasPrefix(secret, "whsec_") {
		t.Fatalf("secret of %d bytes, %v", len(raw), err)
	}
	h := http.Header{}
	if err := sign(h, "msg_1", time.Now(), body, secret, old); err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{secret, old} {
		theirs, err := standard.NewWebhook(s)
		if err != nil {
			t.Fatal(err)
		}
		if err := theirs.Verify(body, h); err != nil {
			t.Errorf("the official library refuses our signature: %v", err)
		}
		if err := Verify(s, h, body); err != nil {
			t.Error(err)
		}
		now := time.Now()
		signature, err := theirs.Sign("msg_2", now, body)
		if err != nil {
			t.Fatal(err)
		}
		one := http.Header{}
		if err := sign(one, "msg_2", now, body, s); err != nil || one.Get("webhook-signature") != signature {
			t.Errorf("sign = %q, %v, want %q", one.Get("webhook-signature"), err, signature)
		}
	}
}

func TestVerifyRefuses(t *testing.T) {
	secret := newSecret()
	signed := func(at time.Time) http.Header {
		h := http.Header{}
		if err := sign(h, "msg_1", at, body, secret); err != nil {
			t.Fatal(err)
		}
		return h
	}
	now := time.Now()
	for name, tt := range map[string]struct {
		secret string
		at     time.Time
		change func(http.Header)
		body   string
	}{
		"another secret":     {secret: newSecret()},
		"no secret":          {secret: "whsec_"},
		"not a secret":       {secret: "whsec_!"},
		"another body":       {body: string(body) + " "},
		"too old":            {at: now.Add(-6 * time.Minute)},
		"from the future":    {at: now.Add(6 * time.Minute)},
		"another ID":         {change: func(h http.Header) { h.Set("webhook-id", "msg_2") }},
		"no ID":              {change: func(h http.Header) { h.Del("webhook-id") }},
		"another time":       {change: func(h http.Header) { h.Set("webhook-timestamp", "1") }},
		"no time":            {change: func(h http.Header) { h.Del("webhook-timestamp") }},
		"no signature":       {change: func(h http.Header) { h.Del("webhook-signature") }},
		"an unknown version": {change: func(h http.Header) { h.Set("webhook-signature", "v2"+h.Get("webhook-signature")[2:]) }},
	} {
		at := tt.at
		if at.IsZero() {
			at = now
		}
		h := signed(at)
		if tt.change != nil {
			tt.change(h)
		}
		s, b := secret, string(body)
		if tt.secret != "" {
			s = tt.secret
		}
		if tt.body != "" {
			b = tt.body
		}
		if err := Verify(s, h, []byte(b)); err == nil || strings.Contains(err.Error(), strings.TrimPrefix(secret, "whsec_")) {
			t.Errorf("%s: Verify = %v", name, err)
		}
	}
	h := signed(now)
	h.Set("webhook-signature", "v2a,xxxx v1, v1,!! junk "+h.Get("webhook-signature"))
	if err := Verify(strings.TrimPrefix(secret, "whsec_"), h, body); err != nil {
		t.Errorf("a valid signature among others: %v", err)
	}
}

func FuzzVerify(f *testing.F) {
	secret, other := newSecret(), newSecret()
	f.Add("msg_1", "1700000000", "v1,K5oZfzN95Z9UVu1EsfQmfVNQhnkZ2pj9o9NDN/H/pI4=", []byte("{}"))
	f.Add("a.b", "-1", "v1, v1a,x", []byte(nil))
	f.Fuzz(func(t *testing.T, id, timestamp, signature string, body []byte) {
		h := http.Header{}
		h.Set("webhook-id", id)
		h.Set("webhook-timestamp", timestamp)
		h.Set("webhook-signature", signature)
		if Verify(secret, h, body) == nil {
			t.Fatal("a forged message verifies")
		}
		if id == "" {
			return
		}
		if err := sign(h, id, time.Now(), body, secret); err != nil {
			t.Fatal(err)
		}
		if err := Verify(secret, h, body); err != nil {
			t.Fatal(err)
		}
		if Verify(other, h, body) == nil {
			t.Fatal("a message verifies with another secret")
		}
	})
}
