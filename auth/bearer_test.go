package auth

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"math"
	"regexp"
	"strings"
	"testing"
	"time"
)

func TestTokenFormat(t *testing.T) {
	secret := strings.Repeat("a", secretLength)
	// The same input gives the same token as in Laravel for Go v0.7.
	const want = "acme_FTwEii7YqQmaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaed3c0793"
	got := formatToken("acme_", 1, secret)
	if got != want {
		t.Errorf("formatToken = %q, want %q", got, want)
	}
	shape := regexp.MustCompile(`^[0-9A-Za-z]{51}[0-9a-f]{8}$`)
	for _, id := range []int64{1, 2, 62, 1 << 40, math.MaxInt64} {
		for _, prefix := range []string{"", "acme_", "acme_live_"} {
			secret := newTokenSecret()
			token := formatToken(prefix, id, secret)
			if !shape.MatchString(strings.TrimPrefix(token, prefix)) {
				t.Errorf("token %d has the wrong shape", id)
			}
			if gotID, digest := parseToken(token); gotID != id || digest != tokenDigest(prefix, secret) {
				t.Errorf("parseToken returned %d for %d", gotID, id)
			}
		}
	}
	if a, b := newTokenSecret(), newTokenSecret(); a == b {
		t.Error("two secrets are the same")
	}
}

func TestParseTokenRefuses(t *testing.T) {
	good := formatToken("acme_", 7, newTokenSecret())
	body := func(id string) string { b := id + strings.Repeat("a", secretLength); return b + checksum(b) }
	for name, value := range map[string]string{
		"empty": "", "short": good[len(good)-58:], "changed secret": good[:30] + "!" + good[31:],
		"wrong checksum": good[:len(good)-8] + "00000000", "upper case checksum": body("0000000000A")[:51] + "ABCDEFGH",
		"no base62": body("-----------"), "too large an ID": body("zzzzzzzzzzz"), "ID zero": body("00000000000"),
		"a negative ID": formatToken("", -1, newTokenSecret()), "spaces": good + " ",
	} {
		if id, digest := parseToken(value); id != 0 || digest != "" {
			t.Errorf("%s: parseToken = %d", name, id)
		}
	}
	// The prefix is part of what is hashed.
	_, a := parseToken(good)
	_, b := parseToken("other_" + strings.TrimPrefix(good, "acme_"))
	if a == b || b == "" {
		t.Error("the digest does not depend on the prefix")
	}
}

func FuzzParseToken(f *testing.F) {
	f.Add("")
	f.Add(formatToken("", 1, newTokenSecret()))
	f.Add(formatToken("acme_", math.MaxInt64, newTokenSecret()))
	f.Add(strings.Repeat("z", 59))
	f.Fuzz(func(t *testing.T, value string) {
		id, digest := parseToken(value)
		if (id == 0) != (digest == "") || id < 0 {
			t.Fatalf("parseToken(%q) = %d, %q", value, id, digest)
		}
		if id == 0 {
			return
		}
		start := len(value) - idLength - secretLength - checksumLength
		secret := value[start+idLength : len(value)-checksumLength]
		if again := formatToken(value[:start], id, secret); again != value {
			t.Fatalf("%q reads as %q", value, again)
		}
	})
}

func TestCredentialAndChallenge(t *testing.T) {
	for header, want := range map[string]string{
		"": "", "Bearer": "", "Bearer ": "", "Basic abc": "", "abc": "", "Bearer abc": "abc", "bearer  abc ": "abc",
	} {
		if got := credential(header); got != want {
			t.Errorf("credential(%q) = %q, want %q", header, got, want)
		}
	}
	for _, tc := range []struct {
		code   string
		scopes []string
		want   string
	}{
		{"", nil, "Bearer"},
		{"invalid_token", nil, `Bearer error="invalid_token"`},
		{"", []string{"a", "b:c"}, `Bearer scope="a b:c"`},
		{"insufficient_scope", []string{"a"}, `Bearer error="insufficient_scope", scope="a"`},
		{"", []string{"a", `b"`}, "Bearer"},
		{"", []string{"two words"}, "Bearer"},
		{"", []string{""}, "Bearer"},
	} {
		if got := bearerChallenge(tc.code, tc.scopes); got != tc.want {
			t.Errorf("bearerChallenge(%q, %q) = %q, want %q", tc.code, tc.scopes, got, tc.want)
		}
	}
}

func TestNewAccessTokenHidesTheToken(t *testing.T) {
	secret := newTokenSecret()
	token := &NewAccessToken{Token: PersonalAccessToken{ID: 1, Name: "CI", Scopes: []string{"a"}}, plainText: formatToken("", 1, secret)}
	var log strings.Builder
	slog.New(slog.NewTextHandler(&log, nil)).Info("made", "token", token, "value", *token)
	slog.New(slog.NewJSONHandler(&log, nil)).Info("made", "token", token)
	b, err := json.Marshal(token)
	if err != nil {
		t.Fatal(err)
	}
	for _, out := range []string{log.String(), string(b), fmt.Sprintf("%v %+v %#v %s", token, *token, token, *token)} {
		if strings.Contains(out, secret) {
			t.Error("the token shows")
		}
	}
	if !strings.Contains(string(b), `"token":{"id":1,"name":"CI"`) || !strings.HasSuffix(token.PlainText(), checksum(token.PlainText()[:51])) {
		t.Errorf("JSON = %s", b)
	}
}

func TestTokenScopes(t *testing.T) {
	scopes := func(options ...TokenOption) (got []string) {
		o := tokenOptions{scopes: []string{"*"}}
		for _, option := range options {
			option(&o)
		}
		return o.scopes
	}
	for name, tc := range map[string]struct {
		got  []string
		want string
		can  bool
	}{
		"by default": {scopes(), `["*"]`, true}, "sorted": {scopes(WithScopes("b", "a", "b")), `["a","b"]`, true},
		"star": {scopes(WithScopes("a", "*")), `["*"]`, true}, "none": {scopes(WithScopes()), `[]`, false},
		"other": {scopes(WithScopes("A", "a:b")), `["A","a:b"]`, false},
	} {
		if b, _ := json.Marshal(tc.got); string(b) != tc.want {
			t.Errorf("%s: %s, want %s", name, b, tc.want)
		}
		if can := (PersonalAccessToken{Scopes: tc.got}).Can("a"); can != tc.can {
			t.Errorf("%s: Can = %v", name, can)
		}
	}
	var o tokenOptions
	if ExpiresIn(time.Hour)(&o); o.lifetime == nil || *o.lifetime != time.Hour {
		t.Error("ExpiresIn did not set the lifetime")
	}
	if err := (PersonalAccessToken{ID: 1}).Revoke(t.Context()); err == nil {
		t.Error("a token that was not loaded can be revoked")
	}
}
