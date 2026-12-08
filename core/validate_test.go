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

func validationFieldNames(t *testing.T, err error) []string {
	t.Helper()
	invalid, ok := errors.AsType[*Error](err)
	if !ok || invalid.Code != "invalid_input" {
		t.Fatalf("expected invalid_input, got %v", err)
	}
	names := make([]string, len(invalid.Fields))
	for i, field := range invalid.Fields {
		names[i] = field.Field
	}
	return names
}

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
	} {
		t.Run(tc.tag, func(t *testing.T) {
			app := New(App{})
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
	app := New(App{})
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
	} {
		t.Run(rule, func(t *testing.T) {
			app := New(App{})
			typ := reflect.StructOf([]reflect.StructField{{
				Name: "Value", Type: reflect.TypeOf(value), Tag: reflect.StructTag(fmt.Sprintf(`json:"value" validate:"%s"`, strings.TrimSpace(rule))),
			}})
			if _, err := app.n.compileInput(typ, true); err == nil {
				t.Fatal("invalid rule passed compilation")
			}
		})
	}
	for name := range builtinRules {
		app := New(App{})
		app.Rule(name, func(string, string) error { return nil })
		requireError(t, app.Build(), "already exists")
	}
	if len(builtinRules) != 41 {
		t.Fatalf("have %d built-in rules, want 41", len(builtinRules))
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
	app := New(App{})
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

func TestNestedValidationPathsAndCycles(t *testing.T) {
	type city struct {
		Name string `json:"city" validate:"required"`
	}
	type item struct {
		Title string `json:"title" validate:"required"`
		Next  *item  `json:"next"`
	}
	type input struct {
		Address  city    `json:"address"`
		Optional city    `json:"optional" validate:"omitempty"`
		Pointer  *city   `json:"pointer" validate:"omitempty"`
		Slice    []item  `json:"slice" validate:"omitempty"`
		Items    []*item `json:"items"`
		Array    [1]item `json:"array"`
	}
	app := New(App{})
	cmd := app.Command(func(context.Context, input) (NoOutput, NoErrors) { return NoOutput{}, nil })
	requireBuild(t, app)
	cycle := &item{}
	cycle.Next = cycle
	in := input{Slice: []item{{}}, Items: []*item{nil, cycle, cycle}}
	_, err := cmd.Call(t.Context(), in)
	want := []string{"address.city", "slice[0].title", "items[1].title", "items[2].title", "array[0].title"}
	if got := validationFieldNames(t, err); !slices.Equal(got, want) {
		t.Fatalf("invalid fields = %q, want %q", got, want)
	}
	valid := input{Address: city{"Rome"}, Array: [1]item{{Title: "first"}}}
	if _, err := cmd.Call(t.Context(), valid); err != nil {
		t.Fatal(err)
	}
}

type validateHookKey struct{}

type hookInput struct {
	Query string `json:"query" http:"query=q" validate:"required"`
	Trace string `json:"trace" http:"header=X-Trace" cli:"flag=trace-id" mcp:"header=X-Trace"`
	Dot   string `json:"dot.name" http:"query=dotted"`
}

func (*hookInput) Validate(ctx context.Context) error {
	err, _ := ctx.Value(validateHookKey{}).(error)
	return err
}

type hookFailure struct{ Forbidden[hookFailure] }

func TestValidateHookErrorTrees(t *testing.T) {
	app := New(App{}, &testChannel{name: "http"}, &testChannel{name: "cli"}, &testChannel{name: "mcp"})
	cmd := app.HTTP("GET /").CLI("hook").MCP("hook").Command(func(context.Context, hookInput) (NoOutput, Err[hookFailure]) {
		return NoOutput{}, nil
	})
	requireBuild(t, app)
	validation := ValidationErrors(FieldError{"trace[0].name", "invalid trace"}, FieldError{"dot.name", "invalid dot"})
	joined := errors.Join(fmt.Errorf("outer: %w", FieldError{"query", "invalid query"}),
		errors.Join(&FieldError{"trace", "invalid header"}, validation))
	ctx := context.WithValue(t.Context(), validateHookKey{}, joined)
	req := channel.Request{Read: func(name string) (channel.Raw, bool, error) {
		return channel.Raw{Text: []string{"value"}}, name == "query", nil
	}}
	for _, tc := range []struct {
		ch   string
		want []string
	}{
		{"http", []string{"q", "X-Trace", "X-Trace[0].name", "dotted"}},
		{"cli", []string{"query", "trace-id", "trace-id[0].name", "dot.name"}},
		{"mcp", []string{"query", "X-Trace", "X-Trace[0].name", "dot.name"}},
	} {
		_, err := cmd.Info().Run(channel.Key{}, ctx, tc.ch, req)
		if got := validationFieldNames(t, err); !slices.Equal(got, tc.want) {
			t.Fatalf("%s fields = %q, want %q", tc.ch, got, tc.want)
		}
	}
	_, err := cmd.Call(ctx, hookInput{Query: "value"})
	if got := validationFieldNames(t, err); !slices.Equal(got, []string{"query", "trace", "trace[0].name", "dot.name"}) {
		t.Fatalf("Call fields = %q", got)
	}
	_, err = cmd.Info().Run(channel.Key{}, ctx, "http", channel.Request{})
	if got := validationFieldNames(t, err); !slices.Equal(got, []string{"q"}) {
		t.Fatalf("tag validation should run first, got %q", got)
	}

	sentinel := errors.New("unexpected")
	mixed := errors.Join(FieldError{"query", "invalid query"}, sentinel)
	for _, original := range []error{sentinel, mixed, hookFailure{}} {
		ctx := context.WithValue(t.Context(), validateHookKey{}, original)
		if _, err := cmd.Call(ctx, hookInput{Query: "value"}); err != original {
			t.Fatalf("Call error = %v, want the original %v", err, original)
		}
	}
	failed := context.WithValue(t.Context(), validateHookKey{}, hookFailure{})
	if _, err := cmd.Info().Run(channel.Key{}, failed, "http", req); ExitCode(err) != 4 {
		t.Fatalf("declared hook failure = %v", err)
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
			app := New(App{})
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
		app := New(App{})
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

func TestCrossFieldValidation(t *testing.T) {
	type embeddedBounds struct {
		Min int `json:"min"`
	}
	type pair struct {
		Code int `json:"code"`
	}
	type nestedRange struct {
		embeddedBounds
		Max   int       `json:"max" validate:"gtefield=Min"`
		Start time.Time `json:"start"`
		End   time.Time `json:"end" validate:"gtfield=Start"`
	}
	type input struct {
		embeddedBounds
		Password    string        `json:"password"`
		Confirm     string        `json:"confirm" validate:"eqfield=Password"`
		OldPass     string        `json:"old_pass"`
		NewPass     string        `json:"new_pass" validate:"nefield=OldPass"`
		Max         int           `json:"max" validate:"gtfield=Min"`
		Low         uint          `json:"low"`
		High        uint          `json:"high" validate:"gtefield=Low"`
		Ceiling     float64       `json:"ceiling"`
		Floor       float64       `json:"floor" validate:"ltfield=Ceiling"`
		MaxDur      time.Duration `json:"max_dur"`
		CurDur      time.Duration `json:"cur_dur" validate:"ltefield=MaxDur"`
		StartAt     time.Time     `json:"start_at"`
		SameInstant time.Time     `json:"same_instant" validate:"eqfield=StartAt"`
		FlagA       bool          `json:"flag_a"`
		FlagB       bool          `json:"flag_b" validate:"nefield=FlagA"`
		PairA       pair          `json:"pair_a"`
		PairB       pair          `json:"pair_b" validate:"eqfield=PairA"`
		OptRef      *string       `json:"opt_ref"`
		OptVal      *string       `json:"opt_val" validate:"eqfield=OptRef"`
		DoublePtr   **int         `json:"double_ptr" validate:"gtfield=Min"`
		OptEnd      *time.Time    `json:"opt_end" validate:"omitempty,gtfield=StartAt"`
		Ranges      []nestedRange `json:"ranges"`
	}

	app := New(App{})
	cmd := app.Command(func(context.Context, input) (NoOutput, NoErrors) { return NoOutput{}, nil })
	requireBuild(t, app)

	utc := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)
	plusTwo := utc.In(time.FixedZone("UTC+2", 2*3600))
	later := utc.Add(time.Hour)
	var nilInt *int
	four := 4
	pFour := &four
	s1, s2 := "abc", "xyz"

	valid := input{
		embeddedBounds: embeddedBounds{Min: 5},
		Password:       "secret",
		Confirm:        "secret",
		OldPass:        "old",
		NewPass:        "new",
		Max:            10,
		Low:            3,
		High:           3,
		Ceiling:        10.5,
		Floor:          9.5,
		MaxDur:         5 * time.Second,
		CurDur:         5 * time.Second,
		StartAt:        utc,
		SameInstant:    plusTwo,
		FlagA:          false,
		FlagB:          true,
		PairA:          pair{Code: 7},
		PairB:          pair{Code: 7},
		OptRef:         &s1,
		OptVal:         nil, // nil pointer skips cross-field rule
		DoublePtr:      &nilInt,
		OptEnd:         &later,
		Ranges:         []nestedRange{{embeddedBounds: embeddedBounds{Min: 2}, Max: 2, Start: utc, End: later}},
	}
	if _, err := cmd.Call(t.Context(), valid); err != nil {
		t.Fatalf("valid input failed: %v", err)
	}

	// Nil target pointer also skips cleanly when OptVal is non-nil.
	nilTarget := valid
	nilTarget.OptRef = nil
	nilTarget.OptVal = &s2
	if _, err := cmd.Call(t.Context(), nilTarget); err != nil {
		t.Fatalf("nil target pointer should skip, got: %v", err)
	}

	invalid := valid
	invalid.Confirm = "wrong"
	invalid.NewPass = "old"
	invalid.Max = 5
	invalid.High = 2
	invalid.Floor = math.NaN()
	invalid.CurDur = 6 * time.Second
	invalid.SameInstant = later
	invalid.FlagB = false
	invalid.PairB = pair{Code: 8}
	invalid.OptVal = &s2
	invalid.DoublePtr = &pFour
	invalid.OptEnd = &utc
	invalid.Ranges = []nestedRange{{embeddedBounds: embeddedBounds{Min: 5}, Max: 4, Start: utc, End: utc}}

	_, err := cmd.Call(t.Context(), invalid)
	want := []string{
		"confirm", "new_pass", "max", "high", "floor", "cur_dur",
		"same_instant", "flag_b", "pair_b", "opt_val", "double_ptr",
		"opt_end", "ranges[0].max", "ranges[0].end",
	}
	if got := validationFieldNames(t, err); !slices.Equal(got, want) {
		t.Fatalf("invalid fields = %q, want %q", got, want)
	}
	for _, msg := range []string{
		"must equal password",
		"must not equal old_pass",
		"must be greater than min",
		"must be at least low",
		"must be less than ceiling",
		"must be at most max_dur",
	} {
		requireError(t, err, msg)
	}
}

func TestCrossFieldValidationBuildErrors(t *testing.T) {
	type ambigA struct{ Shared int }
	type ambigB struct{ Shared int }
	type nonComp struct{ S []int }

	cases := map[string]reflect.Type{
		"empty arg": reflect.TypeFor[struct {
			A string `json:"a" validate:"eqfield="`
		}](),
		"missing target": reflect.TypeFor[struct {
			A string `json:"a" validate:"eqfield=Missing"`
		}](),
		"self reference": reflect.TypeFor[struct {
			Self string `json:"different" validate:"eqfield=Self"`
		}](),
		"unexported target": reflect.TypeFor[struct {
			secret string
			Guess  string `json:"guess" validate:"eqfield=secret"`
		}](),
		"ambiguous promoted": reflect.TypeFor[struct {
			ambigA
			ambigB
			Val int `json:"val" validate:"gtfield=Shared"`
		}](),
		"mismatched types": reflect.TypeFor[struct {
			A int   `json:"a"`
			B int64 `json:"b" validate:"eqfield=A"`
		}](),
		"non-comparable eqfield": reflect.TypeFor[struct {
			A nonComp `json:"a"`
			B nonComp `json:"b" validate:"eqfield=A"`
		}](),
		"non-orderable bool": reflect.TypeFor[struct {
			A bool `json:"a"`
			B bool `json:"b" validate:"gtfield=A"`
		}](),
		"non-orderable struct": reflect.TypeFor[struct {
			A struct{ ID int } `json:"a"`
			B struct{ ID int } `json:"b" validate:"ltfield=A"`
		}](),
	}
	for name, typ := range cases {
		t.Run(name, func(t *testing.T) {
			app := New(App{})
			if _, err := app.n.compileInput(typ, true); err == nil {
				t.Fatal("expected build-time validation error")
			}
		})
	}
	t.Run("self reference without index", func(t *testing.T) {
		_, err := compileRuleWithParent(reflect.TypeFor[struct{ A int }](), Field{Name: "A", Type: reflect.TypeFor[int]()}, rule{"eqfield", "A"}, nil)
		requireError(t, err, "cannot reference itself")
	})
	t.Run("nil parent context", func(t *testing.T) {
		_, err := compileRule(rule{"gtfield", "Start"}, reflect.TypeFor[int](), nil)
		requireError(t, err, "requires struct parent context")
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

func TestIsZeroValueParity(t *testing.T) {
	one := 1
	var nilIntPtr *int
	var nilAny any
	var typedNilAny any = (*int)(nil)
	negZero32 := float32(math.Copysign(0, -1))
	negZero64 := math.Copysign(0, -1)
	nan32 := float32(math.NaN())
	nan64 := math.NaN()

	type holder struct {
		SZero, SNonZero       string
		BZero, BNonZero       bool
		IZero, INonZero       int
		I8Zero, I64NonZero    int8
		I64Val                int64
		UZero, UNonZero       uint
		UptrZero, UptrNonZero uintptr
		F32PosZero            float32
		F32NegZero            float32
		F32NaN                float32
		F32Inf                float32
		F32Val                float32
		F64PosZero            float64
		F64NegZero            float64
		F64NaN                float64
		F64Inf                float64
		F64Val                float64
		PtrNil, PtrNonNil     *int
		PPtrNil, PPtrToNil    **int
		IfaceNil              any
		IfaceTypedNil         any
		IfaceZeroInt          any
		SliceNil, SliceEmpty  []int
		MapNil, MapEmpty      map[string]int
		TimeZero, TimeNow     time.Time
		ArrZero, ArrNonZero   [2]int
		C64Zero, C64NonZero   complex64
		C128Zero, C128NonZero complex128
		ChanNil, ChanNonNil   chan int
		FnNil, FnNonNil       func()
	}
	h := holder{
		SNonZero:      "x",
		BNonZero:      true,
		INonZero:      -1,
		I64NonZero:    1,
		I64Val:        1 << 40,
		UNonZero:      1,
		UptrNonZero:   1,
		F32NegZero:    negZero32,
		F32NaN:        nan32,
		F32Inf:        float32(math.Inf(1)),
		F32Val:        1.25,
		F64NegZero:    negZero64,
		F64NaN:        nan64,
		F64Inf:        math.Inf(-1),
		F64Val:        1.25,
		PtrNonNil:     &one,
		PPtrToNil:     &nilIntPtr,
		IfaceNil:      nilAny,
		IfaceTypedNil: typedNilAny,
		IfaceZeroInt:  0,
		SliceEmpty:    []int{},
		MapEmpty:      map[string]int{},
		TimeNow:       time.Now(),
		ArrNonZero:    [2]int{0, 1},
		C64NonZero:    1i,
		C128NonZero:   1 + 2i,
		ChanNonNil:    make(chan int),
		FnNonNil:      func() {},
	}
	rv := reflect.ValueOf(h)
	rt := rv.Type()
	for i := range rv.NumField() {
		fv := rv.Field(i)
		if got, want := isZeroValue(fv), fv.IsZero(); got != want {
			t.Errorf("field %s (%v): isZeroValue = %t, IsZero = %t", rt.Field(i).Name, fv.Type(), got, want)
		}
	}

	// Verify -0.0 is rejected (matching Go 1.27 reflect.Value.IsZero() == true) and NaN passes required.
	type floatInput struct {
		F32 float32 `json:"f32" validate:"required"`
		F64 float64 `json:"f64" validate:"required"`
	}
	app := New(App{})
	cmd := app.Command(func(context.Context, floatInput) (NoOutput, NoErrors) { return NoOutput{}, nil })
	requireBuild(t, app)
	if _, err := cmd.Call(t.Context(), floatInput{F32: negZero32, F64: negZero64}); err == nil {
		t.Fatal("-0.0 accepted by required")
	}
	if _, err := cmd.Call(t.Context(), floatInput{F32: nan32, F64: nan64}); err != nil {
		t.Fatalf("NaN rejected by required: %v", err)
	}
	if _, err := cmd.Call(t.Context(), floatInput{}); err == nil {
		t.Fatal("+0.0 accepted by required")
	}
}
