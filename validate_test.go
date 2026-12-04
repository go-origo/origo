package gowuwu

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gowuwu/gowuwu/internal/channel"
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
	} {
		t.Run(rule, func(t *testing.T) {
			app := New(App{})
			typ := reflect.StructOf([]reflect.StructField{{
				Name: "Value", Type: reflect.TypeOf(value), Tag: reflect.StructTag(fmt.Sprintf(`json:"value" validate:"%s"`, rule)),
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
	if len(builtinRules) != 20 {
		t.Fatalf("have %d built-in rules, want 20", len(builtinRules))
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
