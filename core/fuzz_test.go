package core

import (
	"net/mail"
	"reflect"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/go-origo/origo/internal/channel"
)

func FuzzChannelTagCheck(f *testing.F) {
	for _, tag := range []string{
		"",
		`json:"value" http:"query=q" cli:"flag=value" mcp:"header=X-Value"`,
		`http:"cookie=session"`,
		`http:"status=201,202"`,
		`http:"header=Set-Cookie" result:"*"`,
		`http:"path=" json:"id"`,
		`http:"bad=tag" http:"query=again"`,
		`http:"unterminated`,
	} {
		f.Add(tag)
	}
	f.Fuzz(func(_ *testing.T, tag string) {
		for _, use := range []channel.Use{channel.Input, channel.Output, channel.Error, channel.ErrorStatus} {
			_ = channel.Check(reflect.StructTag(tag), use)
		}
	})
}

func FuzzReadJSON(f *testing.F) {
	type item struct {
		Count int `json:"count"`
	}
	type payload struct {
		Name  string        `json:"name"`
		Delay time.Duration `json:"delay"`
		Items []*item       `json:"items"`
	}
	plan, err := New(App{}).n.compileInput(reflect.TypeFor[payload](), true)
	if err != nil {
		f.Fatal(err)
	}
	set := NewFieldSet(plan.fields)
	for _, data := range []string{
		"",
		`{}`,
		`{"name":"sync","delay":"250ms","items":[null,{"count":7}]}`,
		`{"delay":123,"items":[{"extra":true}]}`,
		`{"name":"first","name":"second"}`,
		`{"unknown":true}`,
		`{"name":`,
		`null`,
		`[]`,
	} {
		f.Add([]byte(data))
	}
	f.Fuzz(func(_ *testing.T, data []byte) {
		read, err := ReadJSONSet(channel.Key{}, data, set)
		if err != nil {
			return
		}
		src := source{req: channel.Request{Read: read}}
		var dst payload
		_ = src.decode(reflect.ValueOf(&dst).Elem(), plan.channel("http").sources)
	})
}

func FuzzValidation(f *testing.F) {
	type rules struct {
		Required  string        `json:"required" validate:"required"`
		Optional  string        `json:"optional" validate:"omitempty,len=3"`
		Min       string        `json:"min" validate:"min=1"`
		Max       string        `json:"max" validate:"max=500"`
		Gt        float64       `json:"gt" validate:"gt=-1.5"`
		Gte       int64         `json:"gte" validate:"gte=-100"`
		Lt        float64       `json:"lt" validate:"lt=3.5"`
		Lte       time.Duration `json:"lte" validate:"lte=1m"`
		Choice    string        `json:"choice" validate:"oneof=green blue"`
		Email     string        `json:"email" validate:"email"`
		URL       string        `json:"url" validate:"url"`
		UUID      string        `json:"uuid" validate:"uuid"`
		Alpha     string        `json:"alpha" validate:"alpha"`
		Alphanum  string        `json:"alphanum" validate:"alphanum"`
		Numeric   string        `json:"numeric" validate:"numeric"`
		ASCII     string        `json:"ascii" validate:"ascii"`
		Start     string        `json:"start" validate:"startswith=pre"`
		End       string        `json:"end" validate:"endswith=fix"`
		Contains  string        `json:"contains" validate:"contains=mid"`
		IP        string        `json:"ip" validate:"ip"`
		IPv4      string        `json:"ipv4" validate:"ipv4"`
		IPv6      string        `json:"ipv6" validate:"ipv6"`
		CIDR      string        `json:"cidr" validate:"cidr"`
		Hostname  string        `json:"hostname" validate:"hostname"`
		FQDN      string        `json:"fqdn" validate:"fqdn"`
		Date      string        `json:"date" validate:"datetime=2006-01-02"`
		E164      string        `json:"e164" validate:"e164"`
		SemVer    string        `json:"semver" validate:"semver"`
		Hex       string        `json:"hex" validate:"hexcolor"`
		Lower     string        `json:"lower" validate:"lowercase"`
		Upper     string        `json:"upper" validate:"uppercase"`
		Excludes  string        `json:"excludes" validate:"excludes=bad"`
		Pattern   string        `json:"pattern" validate:"regexp=^[a-z]+$"`
		Tags      []string      `json:"tags" validate:"unique"`
		Reference int64         `json:"reference"`
		Eq        int64         `json:"eq" validate:"eqfield=Reference"`
		Ne        int64         `json:"ne" validate:"nefield=Reference"`
		Greater   int64         `json:"greater" validate:"gtfield=Reference"`
		AtLeast   int64         `json:"atleast" validate:"gtefield=Reference"`
		Less      int64         `json:"less" validate:"ltfield=Reference"`
		AtMost    int64         `json:"atmost" validate:"ltefield=Reference"`
		ULID      string        `json:"ulid" validate:"ulid"`
		Base64    string        `json:"base64" validate:"base64"`
		JSON      string        `json:"json" validate:"json"`
		MAC       string        `json:"mac" validate:"mac"`
		Zone      string        `json:"zone" validate:"timezone"`
		Digits    string        `json:"digits" validate:"digits=4"`
		Step      float64       `json:"step" validate:"multipleof=0.1"`
		IntStep   int64         `json:"int_step" validate:"multipleof=7"`
		Before    time.Time     `json:"before" validate:"before=2030-01-01"`
		After     time.Time     `json:"after" validate:"after=now-1h"`
	}
	covered := map[string]bool{}
	for field := range reflect.TypeFor[rules]().Fields() {
		for _, rule := range readRules(field.Tag) {
			covered[rule.name] = true
		}
	}
	for rule := range builtinRules {
		if !covered[rule] {
			f.Fatalf("missing builtin rule %q", rule)
		}
	}

	type payload struct {
		Rules []*rules `json:"rules"`
	}
	plan, err := New(App{}).n.compileInput(reflect.TypeFor[payload](), true)
	if err != nil {
		f.Fatal(err)
	}
	for _, s := range []string{"", "π", "green", "123", "prefixmidfix", "ada@example.org", "https://example.org/a", "550e8400-E29B-41d4-A716-446655440000", "127.0.0.1", "::1", "192.0.2.0/24", "example.org", "2026-12-05", "+3901234567", "1.2.3-beta", "#abc", "01ARZ3NDEKTSV4RRFFQ69G5FAV", "aGk=", `{"a":1}`, "00:00:5e:00:53:01", "Europe/Rome", "1234"} {
		f.Add(s, 1.25, int64(-2), int64(time.Second))
	}
	f.Add("\xff", -4.25, int64(-1<<63), int64(1<<63-1))
	f.Fuzz(func(_ *testing.T, s string, n float64, i, nanos int64) {
		in := payload{Rules: []*rules{nil, {
			Required: s, Optional: s, Min: s, Max: s, Gt: n, Gte: i, Lt: n,
			Lte: time.Duration(nanos), Choice: s, Email: s, URL: s, UUID: s,
			Alpha: s, Alphanum: s, Numeric: s, ASCII: s, Start: s, End: s, Contains: s,
			IP: s, IPv4: s, IPv6: s, CIDR: s, Hostname: s,
			FQDN: s, Date: s, E164: s, SemVer: s, Hex: s,
			Lower: s, Upper: s, Excludes: s, Pattern: s, Tags: []string{s, "green"},
			Reference: nanos, Eq: i, Ne: i, Greater: i, AtLeast: i,
			Less: i, AtMost: i, ULID: s, Base64: s, JSON: s, MAC: s, Zone: s,
			Digits: s, Step: n, IntStep: i, Before: time.Unix(0, nanos), After: time.Unix(0, nanos),
		}}}
		_ = plan.channel("").validate(reflect.ValueOf(in), nil)
	})
}

func FuzzStringRuneLenBounds(f *testing.F) {
	for _, s := range []string{
		"", "a", "ab", "abc", "abcd", "abcde",
		"π", "πβ", "😀", "😀😀", "a😀b",
		"\xff", "\xff\xfe", "\xc3\x28", "a\xffb\xfe",
		"hello world 1234567890",
	} {
		for _, limit := range []int{-1, 0, 1, 2, 3, 4, 5, 8, 16} {
			f.Add(s, limit)
		}
	}
	ops := []ruleOp{opMin, opMax, opLen, opGt, opGte, opLt, opLte}
	f.Fuzz(func(t *testing.T, s string, limit int) {
		count := utf8.RuneCountInString(s)
		for _, op := range ops {
			got := checkStringRuneLen(op, s, limit)
			want := withinOp(op, count, limit)
			if got != want {
				t.Fatalf("op=%d len=%d runes=%d limit=%d s=%q: got %t, want %t", op, len(s), count, limit, s, got, want)
			}
		}
	})
}

func FuzzEmailMatchesNetMail(f *testing.F) {
	for _, s := range []string{
		"ada@example.org", "A.B+tag@sub-domain.example", "a_b@localhost",
		".a@b", "a.@b", "a@.b", "a@b.", "a..b@c", "a@b..c", "a@b@c", "@", "",
		"Reader <a@b>", `"quoted name"@example.org`, "a@[127.0.0.1]", "π@例.org",
		"a@example.org\r\nBcc: other@example.org", "a@\xff", "a\x00@b",
	} {
		f.Add(s)
	}
	rule := compiledRule{op: opEmail}
	f.Fuzz(func(t *testing.T, s string) {
		addr, err := mail.ParseAddress(s)
		want := err == nil && addr.Address == s
		if got := rule.matches(reflect.ValueOf(s)); got != want {
			t.Fatalf("email %q: got %t, want %t", s, got, want)
		}
	})
}
