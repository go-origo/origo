package core

import (
	"context"
	"errors"
	"fmt"
	"math"
	"reflect"
	"slices"
	"testing"
	"time"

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
	app := New(channel.Key{}, App{})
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
	app := New(channel.Key{}, App{}, &testChannel{name: "http"}, &testChannel{name: "cli"}, &testChannel{name: "mcp"})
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
	app := New(channel.Key{}, App{})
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
