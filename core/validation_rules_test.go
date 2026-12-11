package core

import (
	"context"
	"errors"
	"fmt"
	"math"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/go-origo/origo/internal/channel"
)

func TestCompiledValidationRules(t *testing.T) {
	for _, tc := range []struct {
		tag       string
		good, bad any
	}{
		{"required", "yes", ""},
		{"min=2", "πβ", "π"},
		{"min=2.0", "πβ", "π"},
		{"max=2", []int{1, 2}, []int{1, 2, 3}},
		{"len=2", "πβ", "abc"},
		{"gt=2.5", 2.6, 2.5},
		{"gte=2", uint(2), uint(1)},
		{"lt=2", int64(1), int64(2)},
		{"lte=-2", -2, -1},
		{"oneof=green blue", "blue", "red"},
		{"email", "reader@example.org", "Reader <reader@example.org>"},
		{"url", "https://example.org/a", "https:///a"},
		{"uuid", "550e8400-E29B-41d4-A716-446655440000", "550e8400e29b41d4a716446655440000"},
		{"alpha", "Letters", "Letters1"},
		{"alphanum", "Letters1", "Letters_1"},
		{"numeric", "012", "+12"},
		{"ascii", "abc-123", "π"},
		{"startswith=pre", "prefix", "suffix"},
		{"endswith=fix", "prefix", "fixed"},
		{"contains=mid", "inmiddle", "outside"},
		{"ip", "2001:db8::1", "not-an-ip"},
		{"ipv4", "192.0.2.1", "::1"},
		{"ipv6", "2001:db8::1", "::ffff:192.0.2.1"},
		{"cidr", "10.0.0.0/8", "10.0.0.1"},
		{"hostname", "api-1.example.com", "bad_host.com"},
		{"fqdn", "sub.example.co.uk", "localhost"},
		{"datetime=RFC3339", "2026-12-05T10:35:44Z", "2026-12-05"},
		{"datetime=2006-01-02", "2026-12-05", "12/05/2026"},
		{"e164", "+14155552671", "14155552671"},
		{"semver", "1.2.3-alpha.1+build.4", "v1.2.3"},
		{"hexcolor", "#1a2B3c", "#12345"},
		{"lowercase", "lower-123", "Lower"},
		{"uppercase", "UPPER-123", "Upper"},
		{"excludes=admin", "member", "superadmin"},
		{"regexp=^[a-z]+-[0-9]+$", "abc-123", "ABC-123"},
		{"unique", []string{"a", "b"}, []string{"a", "b", "a"}},
		{"unique", [3]int{1, 2, 3}, [3]int{1, 2, 1}},
		{"min=9223372036854775807ns", time.Duration(1<<63 - 1), time.Duration(1<<63 - 2)},
		{"max=1m30s", 90 * time.Second, 91 * time.Second},
		{"gt=1s", time.Second + 1, time.Second},
		{"gte=1s", time.Second, time.Second - 1},
		{"lt=1s", time.Second - 1, time.Second},
		{"lte=1s", time.Second, time.Second + 1},
		{"ulid", "01ARZ3NDEKTSV4RRFFQ69G5FAV", "81ARZ3NDEKTSV4RRFFQ69G5FAV"},
		{"ulid", "01arz3ndektsv4rrffq69g5fav", "01ARZ3NDEKTSV4RRFFQ69G5FAU"},
		{"base64", "aGVsbG8=", "aGVsbG8"},
		{"base64", "aGk=", "aGl="},
		{"base64", "aGVs", "aGVs\nbG8="},
		{"json", `{"a":[1,true,null]}`, `{"a":1,"a":2}`},
		{"json", `"text"`, `{a:1}`},
		{"mac", "00:00:5e:00:53:01", "00:00:5e:00:53"},
		{"timezone", "Europe/Rome", "Local"},
		{"timezone", "UTC", "Mars/Olympus"},
		{"timezone", "America/New_York", "../zoneinfo/UTC"},
		{"digits=6", "012345", "01234a"},
		{"digits=6", "000000", "1234567"},
		{"multipleof=5", 15, 16},
		{"multipleof=5", int8(-10), int8(-11)},
		{"multipleof=3", uint64(1 << 63 / 3 * 3), uint64(1 << 63)},
		{"multipleof=0.1", 0.3, 0.35},
		{"multipleof=0.25", float32(1.75), float32(1.8)},
		{"multipleof=0.5", 1e9 + 0.5, 1e9 + 0.25},
		{"multipleof=15m", 45 * time.Minute, 50 * time.Minute},
		{"before=2026-01-01", time.Date(2025, 12, 31, 23, 59, 59, 0, time.UTC), time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)},
		{"after=2026-01-01T00:00:00+01:00", time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), time.Date(2025, 12, 31, 23, 0, 0, 0, time.UTC)},
		{"before=now", time.Now().Add(-time.Hour), time.Now().Add(time.Hour)},
		{"after=now", time.Now().Add(time.Hour), time.Now().Add(-time.Hour)},
		{"after=now-24h", time.Now().Add(-time.Hour), time.Now().Add(-25 * time.Hour)},
		{"before=now+1h", time.Now().Add(30 * time.Minute), time.Now().Add(2 * time.Hour)},
	} {
		t.Run(tc.tag, func(t *testing.T) {
			app := New(channel.Key{}, App{})
			typ := reflect.StructOf([]reflect.StructField{{
				Name: "Value", Type: reflect.TypeOf(tc.good), Tag: reflect.StructTag(fmt.Sprintf(`json:"value" validate:"%s"`, tc.tag)),
			}})
			plan, err := app.n.compileInput(typ, true)
			if err != nil {
				t.Fatal(err)
			}
			for _, value := range []any{tc.good, tc.bad} {
				input := reflect.New(typ)
				input.Elem().Field(0).Set(reflect.ValueOf(value))
				err := (&call{src: source{own: input.Elem()}}).fill(t.Context(), input.Interface(), plan)
				if reflect.DeepEqual(value, tc.good) {
					if err != nil {
						t.Fatalf("good value = %v", err)
					}
				} else if got := validationFieldNames(t, err); !slices.Equal(got, []string{"value"}) {
					t.Fatalf("invalid fields = %q", got)
				}
			}
		})
	}
}

func TestValidationRejectsInvalidRulesAtBuild(t *testing.T) {
	type invalidLeaf struct {
		Delay *time.Duration `json:"delay" validate:"min=10"`
	}
	type invalidTree struct {
		Tree []*invalidTree `json:"tree"`
		Leaf [1]invalidLeaf `json:"leaf"`
	}
	app := New(channel.Key{}, App{})
	app.Command(func(context.Context, invalidTree) (NoOutput, NoErrors) { return NoOutput{}, nil })
	requireError(t, app.Build(), "min needs a Go duration")
	for rule, value := range map[string]any{
		"unknown": "", "min=NaN": 0.0, "max=+Inf": 0.0, "len=2": 1,
		"gt=bad": "", "oneof=": "", "ascii": false, "endswith=": "", "uuid=y": "",
		"ip=x": "", "ipv4=x": "", "ipv6=x": "", "cidr=x": "", "hostname=x": "",
		"fqdn=x": "", "e164=x": "", "semver=x": "", "hexcolor=x": "",
		"lowercase=x": "", "uppercase=x": "", "datetime=": "", "excludes=": "",
		"regexp=": "", "regexp=[": "", "ip": 1, "unique=x": []string{},
		"unique": "", "unique ": [][]int{},
		"ulid=x": "", "base64=x": "", "json=x": "", "mac=x": "", "timezone=x": "",
		"ulid": 1, "json": []byte{}, "timezone": time.Time{},
		"digits": "", "digits=0": "", "digits=-1": "", "digits=x": "", "digits=3": 123,
		"multipleof": 1, "multipleof=0": 1, "multipleof=-2": 1, "multipleof=1.5": 1,
		"multipleof=x": 1.0, "multipleof=+Inf": 1.0, "multipleof=NaN": 1.0, "multipleof=0 ": uint(1),
		"multipleof=0s": time.Second, "multipleof=-1s": time.Second, "multipleof=2": "",
		"before": time.Time{}, "before=": time.Time{}, "before=tomorrow": time.Time{},
		"before=now1h": time.Time{}, "after=now+x": time.Time{}, "after=2026-13-01": time.Time{},
		"after=now": "", "before=2026-01-01": time.Second,
	} {
		t.Run(rule, func(t *testing.T) {
			app := New(channel.Key{}, App{})
			typ := reflect.StructOf([]reflect.StructField{{
				Name: "Value", Type: reflect.TypeOf(value), Tag: reflect.StructTag(fmt.Sprintf(`json:"value" validate:"%s"`, strings.TrimSpace(rule))),
			}})
			if _, err := app.n.compileInput(typ, true); err == nil {
				t.Fatal("invalid rule passed compilation")
			}
		})
	}
	for name := range builtinRules {
		app := New(channel.Key{}, App{})
		app.Rule(name, func(string, string) error { return nil })
		requireError(t, app.Build(), "already exists")
	}
	if len(builtinRules) != 50 {
		t.Fatalf("have %d built-in rules, want 50", len(builtinRules))
	}
}

func TestValidatePointerRulesAndCustomDispatch(t *testing.T) {
	type input struct {
		Optional *string        `json:"optional" validate:"omitempty,len=2"`
		Required *string        `json:"required" validate:"min=2,required"`
		Value    *string        `json:"value" validate:"case=upper"`
		Pointer  *string        `json:"pointer" validate:"direct=yes"`
		Duration *time.Duration `json:"duration" validate:"min=1s"`
	}
	app := New(channel.Key{}, App{})
	valueCalls, pointerCalls := 0, 0
	app.Rule("case", func(v string, arg string) error {
		valueCalls++
		if arg == "upper" && v != strings.ToUpper(v) {
			return errors.New("must be uppercase")
		}
		return nil
	})
	app.Rule("direct", func(v *string, arg string) error {
		pointerCalls++
		if *v != arg {
			return errors.New("does not match")
		}
		return nil
	})
	cmd := app.Command(func(context.Context, input) (NoOutput, NoErrors) { return NoOutput{}, nil })
	requireBuild(t, app)
	_, err := cmd.Call(t.Context(), input{})
	if got := validationFieldNames(t, err); !slices.Equal(got, []string{"required"}) || valueCalls != 0 || pointerCalls != 0 {
		t.Fatalf("nil pointers = %q, custom calls = %d and %d", got, valueCalls, pointerCalls)
	}
	requireError(t, err, "is required")

	bad, good, yes := "x", "OK", "yes"
	short, long := time.Millisecond, time.Second
	_, err = cmd.Call(t.Context(), input{&bad, &good, &bad, &good, &short})
	if got := validationFieldNames(t, err); !slices.Equal(got, []string{"optional", "value", "pointer", "duration"}) {
		t.Fatalf("invalid fields = %q", got)
	}
	if _, err := cmd.Call(t.Context(), input{nil, &good, &good, &yes, &long}); err != nil {
		t.Fatal(err)
	}
	if valueCalls != 2 || pointerCalls != 2 {
		t.Fatalf("custom calls = %d and %d", valueCalls, pointerCalls)
	}
}

func TestNewFormatAndCollectionValidation(t *testing.T) {
	maxHost := strings.Repeat("a", 63) + "." + strings.Repeat("b", 63) + "." + strings.Repeat("c", 63) + "." + strings.Repeat("d", 61)
	if len(maxHost) != 253 {
		t.Fatalf("maxHost len = %d", len(maxHost))
	}
	for _, tc := range []struct {
		rule string
		good []string
		bad  []string
	}{
		{"ip", []string{"127.0.0.1", "::1", "::ffff:192.0.2.1"}, []string{"", "999.0.0.1", "10.0.0.0/8", "host"}},
		{"ipv4", []string{"0.0.0.0", "192.0.2.1"}, []string{"", "::1", "::ffff:192.0.2.1", "256.0.0.1"}},
		{"ipv6", []string{"::1", "2001:db8::1"}, []string{"", "192.0.2.1", "::ffff:192.0.2.1", "2001:db8:::1"}},
		{"cidr", []string{"10.0.0.0/8", "2001:db8::/32"}, []string{"", "10.0.0.1", "10.0.0.0/33", "2001:db8::/129"}},
		{"hostname", []string{"localhost", "a", "api-1.internal", "123.example", maxHost}, []string{"", "example.com.", ".example.com", "a..b", "-a.com", "a-.com", "a_b.com", strings.Repeat("a", 64), maxHost + "x"}},
		{"fqdn", []string{"example.com", "sub.example.co.uk", "example.xn--p1ai"}, []string{"", "localhost", "example.c", "example.123", "192.168.1.1", "192.168.1.10", "example.1a", "example.com.", ".example.com", "-a.com"}},
		{"datetime=RFC3339", []string{"2026-12-05T10:35:44Z", "2026-12-05T10:35:44+02:00"}, []string{"", "2026-12-05", "not-a-time"}},
		{"datetime=2006-01-02", []string{"2026-12-05"}, []string{"", "2026-12-05T10:35:44Z", "12/05/2026"}},
		{"e164", []string{"+12", "+14155552671", "+442071838750"}, []string{"", "14155552671", "+0123", "+1", "+1234567890123456", "+1-415-555-2671"}},
		{"semver", []string{"0.0.0", "1.2.3", "1.0.0-alpha.1", "1.0.0+build.1", "1.0.0-beta.2+exp.sha"}, []string{"", "v1.0.0", "01.0.0", "1.0", "1.0.0-", "1.0.0+", "1.0.0-alpha..1"}},
		{"hexcolor", []string{"#fff", "#FFFF", "#1a2B3c", "#1a2B3c4D"}, []string{"", "fff", "#12", "#12345", "#1234567", "#123456789", "#gggggg"}},
		{"lowercase", []string{"", "hello", "hello-123"}, []string{"Hello", "HELLO"}},
		{"uppercase", []string{"", "HELLO", "HELLO-123"}, []string{"Hello", "hello"}},
		{"excludes=admin", []string{"", "user", "adm"}, []string{"admin", "superadmin"}},
		{"regexp=^[a-z]+=[0-9]+$", []string{"a=1", "abc=42"}, []string{"", "A=1", "abc=x"}},
	} {
		t.Run(tc.rule, func(t *testing.T) {
			app := New(channel.Key{}, App{})
			typ := reflect.StructOf([]reflect.StructField{{
				Name: "Value", Type: reflect.TypeFor[string](), Tag: reflect.StructTag(fmt.Sprintf(`json:"value" validate:"%s"`, tc.rule)),
			}})
			plan, err := app.n.compileInput(typ, true)
			if err != nil {
				t.Fatal(err)
			}
			for _, g := range tc.good {
				in := reflect.New(typ)
				in.Elem().Field(0).SetString(g)
				if err := (&call{src: source{own: in.Elem()}}).fill(t.Context(), in.Interface(), plan); err != nil {
					t.Fatalf("good %q failed: %v", g, err)
				}
			}
			for _, b := range tc.bad {
				in := reflect.New(typ)
				in.Elem().Field(0).SetString(b)
				err := (&call{src: source{own: in.Elem()}}).fill(t.Context(), in.Interface(), plan)
				if got := validationFieldNames(t, err); !slices.Equal(got, []string{"value"}) {
					t.Fatalf("bad %q got %q", b, got)
				}
			}
		})
	}

	t.Run("unique runtime", func(t *testing.T) {
		type input struct {
			Tags []string `json:"tags" validate:"unique"`
			Any  []any    `json:"any" validate:"unique"`
		}
		app := New(channel.Key{}, App{})
		cmd := app.Command(func(context.Context, input) (NoOutput, NoErrors) { return NoOutput{}, nil })
		requireBuild(t, app)
		if _, err := cmd.Call(t.Context(), input{Tags: nil}); err != nil {
			t.Fatal(err)
		}
		if _, err := cmd.Call(t.Context(), input{Tags: []string{"only"}}); err != nil {
			t.Fatal(err)
		}
		if _, err := cmd.Call(t.Context(), input{Tags: []string{"a", "b"}, Any: []any{1, "1"}}); err != nil {
			t.Fatal(err)
		}
		_, err := cmd.Call(t.Context(), input{Tags: []string{"a", "a"}, Any: []any{[]int{1}, []int{2}}})
		if got := validationFieldNames(t, err); !slices.Equal(got, []string{"tags", "any"}) {
			t.Fatalf("invalid fields = %q", got)
		}
		requireError(t, err, "must contain unique items")
	})
}

func TestRegexValidatorParity(t *testing.T) {
	origUUID := regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
	origE164 := regexp.MustCompile(`^\+[1-9]\d{1,14}$`)
	origHexcolor := regexp.MustCompile(`^#(?:[0-9a-fA-F]{3}|[0-9a-fA-F]{4}|[0-9a-fA-F]{6}|[0-9a-fA-F]{8})$`)
	origCode := regexp.MustCompile(`^[a-z][a-z0-9_]*$`)

	cases := []string{
		"", " ", "\t", "\n", "\r", "\f", "\v", "\x00", "\xff", "\xc3\x28", "π", "😀",
		// UUID cases
		"550e8400-e29b-41d4-a716-446655440000",
		"550E8400-E29B-41D4-A716-446655440000",
		"01234567-89ab-cdef-ABCD-EF0123456789",
		"550e8400-e29b-41d4-a716-44665544000",
		"550e8400-e29b-41d4-a716-4466554400000",
		"550e8400e29b41d4a716446655440000",
		"550e8400_e29b-41d4-a716-446655440000",
		"550e8400-e29b_41d4-a716-446655440000",
		"550e8400-e29b-41d4_a716-446655440000",
		"550e8400-e29b-41d4-a716_446655440000",
		"550e840g-e29b-41d4-a716-446655440000",
		"550e8400-e29b-41d4-a716-446655440000\n",
		" 550e8400-e29b-41d4-a716-446655440000",
		"550e8400-e29b-41d4-a716-44665544000\xff",
		// E.164 cases
		"+", "+0", "+1", "+01", "+012", "+10", "+12", "+99",
		"+14155552671", "+123456789012345", "+1234567890123456",
		"14155552671", "++123", "+12a", "+12\n", "+12 ", "+1π", "+1\xff",
		// Hexcolor cases
		"#", "#0", "#12", "#abc", "#ABC", "#123", "#abcd", "#ABCD", "#12345",
		"#1a2B3c", "#1234567", "#1a2B3c4D", "#123456789", "#ggg", "#123g",
		"#12345g", "#1234567g", "abc", "#abc\n", " #abc", "#abπ", "#ab\xff",
		// Error code cases
		"a", "z", "a0", "a_", "a_0_z", "A", "0a", "_a", "a-b", "aB", "a b", "a\n", "aπ", "a\xff",
	}
	for b := range byte(128) {
		ch := string(b)
		cases = append(cases,
			"550e8400-e29b-41d4-a716-44665544000"+ch,
			"+"+ch+"1",
			"+1"+ch,
			"#ab"+ch,
			ch+"a",
			"a"+ch,
		)
	}

	for _, s := range cases {
		if got, want := isUUID(s), origUUID.MatchString(s); got != want {
			t.Errorf("isUUID(%q) = %t, want %t", s, got, want)
		}
		if got, want := isE164(s), origE164.MatchString(s); got != want {
			t.Errorf("isE164(%q) = %t, want %t", s, got, want)
		}
		if got, want := isHexcolor(s), origHexcolor.MatchString(s); got != want {
			t.Errorf("isHexcolor(%q) = %t, want %t", s, got, want)
		}
		if got, want := isErrorCode(s), origCode.MatchString(s); got != want {
			t.Errorf("isErrorCode(%q) = %t, want %t", s, got, want)
		}
	}

	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			if !semverRule().MatchString("1.2.3-alpha.1+build.4") || semverRule().MatchString("v1.2.3") {
				t.Error("lazy semverRule mismatch")
			}
		})
	}
	wg.Wait()
}

func TestCheckStringRuneLenExhaustive(t *testing.T) {
	ops := []ruleOp{opMin, opMax, opLen, opGt, opGte, opLt, opLte}
	inputs := []string{
		"", "a", "ab", "abc", "abcd", "abcde", "abcdef", "abcdefg", "abcdefgh", "abcdefghi",
		"π", "πβ", "πβγ", "πβγδ", "πβγδε",
		"€", "€€", "€€€", "€€€€", "€€€€€",
		"😀", "😀😀", "😀😀😀", "😀😀😀😀", "😀😀😀😀😀",
		"\xff", "\xff\xfe", "\xff\xfe\xfd", "\xff\xfe\xfd\xfc", "\xff\xfe\xfd\xfc\xfb",
		"a😀π€\xff\xc3\x28b",
		strings.Repeat("a", 65),
		strings.Repeat("😀", 17),
	}
	limits := []int{
		math.MinInt, -100, -1, 0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 16, 17, 18, 64, 65, 66,
		math.MaxInt - 1, math.MaxInt,
	}
	for _, s := range inputs {
		count := utf8.RuneCountInString(s)
		for _, op := range ops {
			for _, limit := range limits {
				got := checkStringRuneLen(op, s, limit)
				want := withinOp(op, count, limit)
				if got != want {
					t.Fatalf("checkStringRuneLen(op=%d, %q [len=%d, runes=%d], limit=%d) = %t, want %t",
						op, s, len(s), count, limit, got, want)
				}
			}
		}
	}
}

func TestURLSchemeValidation(t *testing.T) {
	r := compiledRule{op: opURL}
	for input, want := range map[string]bool{
		"https://example.test/":    true,
		"HTTP://example.test/":     true,
		"https:///path":            false,
		"file:///tmp/fixture":      false,
		"mailto:test@example.test": false,
		"/path":                    false,
	} {
		if got := r.matches(reflect.ValueOf(input)); got != want {
			t.Errorf("url validation for %q = %t, want %t", input, got, want)
		}
	}
}

func TestRelativeTimeMessages(t *testing.T) {
	for tag, want := range map[string]string{
		"before=now":                 "must be in the past",
		"after=now":                  "must be in the future",
		"after=now+0s":               "must be in the future",
		"before=now-1h30m":           "must be more than 1h30m ago",
		"after=now-24h":              "must be after 24h ago",
		"before=now+1h":              "must be before 1h from now",
		"after=now+24h":              "must be more than 24h from now",
		"before=2030-01-01":          "must be before 2030-01-01",
		"after=2026-01-01T00:00:00Z": "must be after 2026-01-01T00:00:00Z",
	} {
		name, arg, _ := strings.Cut(tag, "=")
		c, err := compileRule(rule{name, arg}, reflect.TypeFor[time.Time](), nil)
		if err != nil {
			t.Fatalf("%s: %v", tag, err)
		}
		if c.message != want {
			t.Errorf("%s: message = %q, want %q", tag, c.message, want)
		}
	}
}
