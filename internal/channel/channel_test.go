package channel

import (
	"bytes"
	"encoding/json/jsontext"
	"math"
	"reflect"
	"regexp"
	"testing"
	"time"
)

func TestTags(t *testing.T) {
	for _, tc := range []struct {
		tag           reflect.StructTag
		ch, kind, val string
		tagged, outer bool
	}{
		{`json:"id"`, "http", "", "", false, false},
		{`http:"path=id"`, "http", "path", "id", true, false},
		{`http:"body"`, "http", "body", "", true, false},
		{`ws:"cookie=session"`, "ws", "cookie", "session", true, true},
		{`grpc:"header=X-Token"`, "grpc", "header", "X-Token", true, true},
		{`cli:"flag=very-long"`, "cli", "flag", "very-long", true, true},
	} {
		kind, val, ok := Tag(tc.tag, tc.ch)
		if kind != tc.kind || val != tc.val || ok != tc.tagged || Tagged(tc.tag) != tc.tagged || IsOutside(tc.tag) != tc.outer {
			t.Errorf("%s: Tag = %q, %q, %t, Tagged = %t, IsOutside = %t", tc.tag, kind, val, ok, Tagged(tc.tag), IsOutside(tc.tag))
		}
		if err := Check(tc.tag, Input); err != nil {
			t.Errorf("%s: Check(Input) = %v", tc.tag, err)
		}
	}
	for _, tc := range []struct {
		tag reflect.StructTag
		use Use
	}{
		{`http:"query=q"`, Output},
		{`http:"status=400"`, Output},
		{`http:"status=200"`, ErrorStatus},
		{`http:"status=201,201"`, Output},
		{`http:"body=name"`, Input},
		{`mcp:"header="`, Input},
		{`grpc:"field=19000"`, Output},
		{`cli:"flag=1"`, Input},
		{`header:"Host"`, Input},
	} {
		if err := Check(tc.tag, tc.use); err == nil {
			t.Errorf("Check(%s, %d) succeeded", tc.tag, tc.use)
		}
	}
}

func TestTagRuleMatchers(t *testing.T) {
	rules := []struct {
		name string
		re   *regexp.Regexp
		fn   func(string) bool
	}{
		{"name", regexp.MustCompile(`^[A-Za-z0-9_-]+$`), isValidName},
		{"grpcHeader", regexp.MustCompile(`^[A-Za-z0-9_.-]+$`), isValidGRPCHeader},
		{"flag", regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_-]*$`), isValidFlag},
	}

	inputs := []string{
		"",
		"a", "Z", "0", "_", "-", ".",
		"aZ09_-", "aZ09_.-", "-leading", "_leading", ".leading", "0leading",
		"X-Request-Id", "grpc.trace-bin", "my_flag-1",
		"with space", "a/b", "a:b", "a\nb", "a\x00b",
		"café", "日本語", "\x80", "\xff",
	}
	// Test every single byte value as a 1-byte string, as a prefix before "a", and as a suffix after "a".
	for b := range 256 {
		ch := string([]byte{byte(b)})
		inputs = append(inputs, ch, ch+"a", "a"+ch)
	}

	for _, rule := range rules {
		t.Run(rule.name, func(t *testing.T) {
			for _, s := range inputs {
				want := rule.re.MatchString(s)
				got := rule.fn(s)
				if got != want {
					t.Errorf("%s(%q) = %t, want %t", rule.name, s, got, want)
				}
			}
			if allocs := testing.AllocsPerRun(100, func() {
				if !rule.fn("X-Header_09") {
					t.Fatal("expected valid")
				}
			}); allocs != 0 {
				t.Errorf("%s allocated %.2f times per run, want 0", rule.name, allocs)
			}
		})
	}
}

func TestPathParam(t *testing.T) {
	for _, tc := range []struct {
		segment, name string
		wild, ok      bool
	}{
		{"{id}", "id", false, true},
		{"{_σ1...}", "_σ1", true, true},
		{"plain", "", false, false},
		{"{...}", "", false, false},
		{"{1id}", "", false, false},
		{"{a-b}", "", false, false},
	} {
		name, wild, ok := PathParam(tc.segment)
		if name != tc.name || wild != tc.wild || ok != tc.ok {
			t.Errorf("PathParam(%q) = %q, %t, %t", tc.segment, name, wild, ok)
		}
	}
}

func TestDurationJSON(t *testing.T) {
	const want = time.Second + 250*time.Millisecond
	data, err := MarshalJSON(want)
	if err != nil || string(data) != `"1.25s"` {
		t.Fatalf("MarshalJSON = %q, %v", data, err)
	}
	var got time.Duration
	if err := UnmarshalJSON(data, &got); err != nil || got != want {
		t.Fatalf("UnmarshalJSON = %v, %v", got, err)
	}
	if err := UnmarshalJSON([]byte("1250"), &got); err == nil {
		t.Fatal("UnmarshalJSON accepted a numeric duration")
	}
	if err := UnmarshalJSON([]byte("null"), &got); err != nil || got != 0 {
		t.Fatalf("UnmarshalJSON(null) = %v, %v", got, err)
	}
	// Escaped JSON string must fall back cleanly to stdlib decoding.
	if err := UnmarshalJSON([]byte(`"\u0031s"`), &got); err != nil || got != time.Second {
		t.Fatalf("UnmarshalJSON(escaped) = %v, %v", got, err)
	}
}

func TestParseDurationBytes(t *testing.T) {
	cases := []string{
		"0", "+0", "-0", "0s", "0ns",
		"1ns", "10us", "10µs", "10μs", "25ms", "3s", "4m", "5h",
		"+1h2m3.5s", "-1h2m3.5s", ".5s", "5.s", "0.000000001s",
		"1.123456789123456789123456789s",
		"9223372036854775807ns",
		"-9223372036854775808ns",
		"9223372036854775808ns",
		"-9223372036854775809ns",
		"2562047h47m16.854775807s",
		"-2562047h47m16.854775808s",
		"2562047h47m16.854775808s",
		"99999999999999999999999ns",
		"", "+", "-", "00", ".s", "-.s", "1", "1x", "1s2", " 1s", "1s ", "1d",
	}
	for _, s := range cases {
		want, wantErr := time.ParseDuration(s)
		got, ok := parseDurationBytes([]byte(s))
		if wantErr == nil {
			if !ok || got != want {
				t.Errorf("parseDurationBytes(%q) = (%v, %t), want (%v, true)", s, got, ok, want)
			}
		} else if ok {
			t.Errorf("parseDurationBytes(%q) = (%v, true), want error (%v)", s, got, wantErr)
		}
	}
	if d, ok := parseDurationBytes([]byte("-9223372036854775808ns")); !ok || d != math.MinInt64 {
		t.Fatalf("MinInt64 = %v, %t", d, ok)
	}
	if allocs := testing.AllocsPerRun(100, func() {
		d, ok := parseDurationBytes([]byte("1h2m3.5s"))
		if !ok || d != time.Hour+2*time.Minute+3500*time.Millisecond {
			t.Fatalf("unexpected duration %v, %t", d, ok)
		}
	}); allocs != 0 {
		t.Fatalf("parseDurationBytes allocated %.2f times per run", allocs)
	}
}

func jsontextQuote(t testing.TB, s string) string {
	t.Helper()
	var buf bytes.Buffer
	enc := jsontext.NewEncoder(&buf, jsontext.AllowInvalidUTF8(true))
	if err := enc.WriteToken(jsontext.String(s)); err != nil {
		t.Fatalf("jsontext.WriteToken(%q): %v", s, err)
	}
	return string(bytes.TrimSuffix(buf.Bytes(), []byte("\n")))
}

func TestAppendJSONString(t *testing.T) {
	var allASCII bytes.Buffer
	for b := range 128 {
		allASCII.WriteByte(byte(b))
	}
	cases := []string{
		"",
		"plain ascii text 123",
		`quotes " and backslash \`,
		"controls \x00\x01\x07\b\t\n\x0b\f\r\x0e\x1f\x7f",
		"html <html> & > \" '",
		"js separators \u2028 and \u2029",
		"unicode café 日本語 🚀",
		"replacement \ufffd already valid",
		"invalid utf8 \xff\xfe\x80\xc0\xaf\xe0\x80\x80 end",
		"\xff",
		"a\xc2b",
		allASCII.String(),
	}
	for _, s := range cases {
		var buf bytes.Buffer
		AppendJSONString(&buf, s)
		want := jsontextQuote(t, s)
		if buf.String() != want {
			t.Errorf("AppendJSONString(%q) = %q, want %q", s, buf.String(), want)
		}
	}
}

func TestUnmarshalJSONStrictPlain(t *testing.T) {
	type payload struct {
		Name string `json:"name"`
	}
	var got payload
	if err := UnmarshalJSONStrictPlain([]byte(`{"name":"ok"}`), &got); err != nil || got.Name != "ok" {
		t.Fatalf("UnmarshalJSONStrictPlain valid = %+v, %v", got, err)
	}
	if err := UnmarshalJSONStrictPlain([]byte(`{"name":"ok","extra":1}`), &got); err == nil {
		t.Fatal("UnmarshalJSONStrictPlain accepted unknown member")
	}
}

func FuzzParseDurationBytes(f *testing.F) {
	for _, seed := range []string{"0", "+0", "-0", "1h2m3.5s", "-10µs", "10μs", "10us", "9223372036854775807ns", "-9223372036854775808ns", ".5s", "5.s", ".s", "1x"} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, s string) {
		want, wantErr := time.ParseDuration(s)
		got, ok := parseDurationBytes([]byte(s))
		if ok && (wantErr != nil || got != want) {
			t.Fatalf("parseDurationBytes(%q) = (%v, true), stdlib = (%v, %v)", s, got, want, wantErr)
		}
		if wantErr == nil && (!ok || got != want) {
			t.Fatalf("parseDurationBytes(%q) = (%v, %t), want (%v, true)", s, got, ok, want)
		}
	})
}

func FuzzAppendJSONString(f *testing.F) {
	for _, seed := range []string{"", "hello", `a"b\c`, "\x00\b\f\n\r\t\x1f", "<>&\u2028\u2029", "\xff\xfe", "café🚀"} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, s string) {
		var buf bytes.Buffer
		AppendJSONString(&buf, s)
		want := jsontextQuote(t, s)
		if buf.String() != want {
			t.Fatalf("AppendJSONString(%q) = %q, want %q", s, buf.String(), want)
		}
	})
}
