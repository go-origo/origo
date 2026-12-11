package core

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"testing"

	"github.com/go-origo/origo/internal/channel"
)

func TestValidationTraversalLimits(t *testing.T) {
	type node struct {
		First  *node  `json:"first"`
		Second *node  `json:"second"`
		Label  string `json:"label" validate:"count"`
	}
	type input struct {
		Nodes []*node `json:"nodes"`
	}
	app := New(channel.Key{}, App{})
	visits := 0
	app.Rule("count", func(value string, _ string) error {
		visits++
		if value == "" {
			return errors.New("empty label")
		}
		return nil
	})
	cmd := app.Command(func(context.Context, input) (NoOutput, NoErrors) { return NoOutput{}, nil })
	requireBuild(t, app)

	t.Run("error budget on invalid aliases", func(t *testing.T) {
		visits = 0
		invalid := &node{}
		nodes := slices.Repeat([]*node{invalid}, maxValidationErrors+4)
		_, err := cmd.Call(t.Context(), input{Nodes: nodes})
		got, ok := errors.AsType[*Error](err)
		if !ok || len(got.Fields) != maxValidationErrors || visits != maxValidationErrors {
			t.Fatalf("got %v with %d rule visits", err, visits)
		}
		for i, field := range got.Fields {
			if want := fmt.Sprintf("nodes[%d].label", i); field.Field != want {
				t.Fatalf("field = %q, want %q", field.Field, want)
			}
		}
	})

	t.Run("valid shared subtree", func(t *testing.T) {
		visits = 0
		root := &node{Label: "leaf"}
		for range 24 {
			root = &node{First: root, Second: root, Label: "branch"}
		}
		if _, err := cmd.Call(t.Context(), input{Nodes: []*node{root}}); err != nil || visits != 25 {
			t.Fatalf("got %v with %d rule visits, want 25", err, visits)
		}
	})

	t.Run("shared node at different depths", func(t *testing.T) {
		leaf := &node{Label: "leaf"}
		deep := leaf
		for range maxValidationDepth / 2 {
			deep = &node{First: deep, Label: "branch"}
		}
		_, err := cmd.Call(t.Context(), input{Nodes: []*node{leaf, deep}})
		got, ok := errors.AsType[*Error](err)
		if !ok || len(got.Fields) != 1 {
			t.Fatalf("got %v, want one depth error", err)
		}
		requireError(t, got.Fields[0], "nodes[1].first")
		requireError(t, got.Fields[0], "exceeds maximum validation depth")
	})
}

func TestValidationMapValues(t *testing.T) {
	type item struct {
		Name string `json:"name" validate:"required"`
	}
	type tree map[string]tree
	type input struct {
		Items map[string]item `json:"items"`
		Tree  tree            `json:"tree"`
	}
	app := New(channel.Key{}, App{}, &testChannel{name: "http"})
	cmd := app.HTTP("POST /").Command(func(context.Context, input) (NoOutput, NoErrors) { return NoOutput{}, nil })
	requireBuild(t, app)

	read := func(field string) (channel.Raw, bool, error) {
		return channel.Raw{JSON: []byte(`{"z":{},"a.b":{},"a":{}}`)}, field == "items", nil
	}
	_, err := cmd.Info().Run(channel.Key{}, t.Context(), "http", channel.Request{Read: read})
	got, ok := errors.AsType[*Error](err)
	if !ok {
		t.Fatalf("Run error = %v", err)
	}
	want := []FieldError{
		{"items[a].name", "is required"},
		{`items["a.b"].name`, "is required"},
		{"items[z].name", "is required"},
	}
	if !slices.Equal(got.Fields, want) {
		t.Fatalf("fields = %v, want %v", got.Fields, want)
	}
	cycle := make(tree)
	cycle["self"] = cycle
	if _, err := cmd.Call(t.Context(), input{Tree: cycle}); err != nil {
		t.Fatal(err)
	}

	type badItem struct {
		Name string `json:"name" validate:"unknown"`
	}
	type badInput struct {
		Items map[int]badItem `json:"items"`
	}
	bad := New(channel.Key{}, App{})
	bad.Command(func(context.Context, badInput) (NoOutput, NoErrors) { return NoOutput{}, nil })
	requireError(t, bad.Build(), `unknown rule "unknown"`)
}

func TestValidationMemoizesSharedMaps(t *testing.T) {
	type tree map[string]struct {
		Children tree   `json:"children"`
		Label    string `json:"label" validate:"count"`
	}
	type input struct {
		Root tree `json:"root"`
	}
	var visits int
	app := New(channel.Key{}, App{})
	app.Rule("count", func(string, string) error {
		visits++
		return nil
	})
	cmd := app.Command(func(context.Context, input) (NoOutput, NoErrors) { return NoOutput{}, nil })
	requireBuild(t, app)
	root := make(tree)
	value := root["first"]
	for range 24 {
		value.Children = root
		root = make(tree)
		root["first"], root["second"] = value, value
	}
	if _, err := cmd.Call(t.Context(), input{Root: root}); err != nil || visits != 48 {
		t.Fatalf("got %v with %d map values visited, want 48", err, visits)
	}
}

func TestValidationMapKeysWithSamePathSpelling(t *testing.T) {
	type item struct {
		Name string `json:"name" validate:"echo"`
	}
	type input struct {
		Items map[any]item `json:"items"`
	}
	app := New(channel.Key{}, App{})
	app.Rule("echo", func(s string, _ string) error { return errors.New(s) })
	cmd := app.Command(func(context.Context, input) (NoOutput, NoErrors) { return NoOutput{}, nil })
	requireBuild(t, app)
	in := input{Items: map[any]item{1: {"int key"}, "1": {"string key"}}}
	want := []FieldError{{"items[1].name", "int key"}, {"items[1].name", "string key"}}
	for range 16 {
		_, err := cmd.Call(t.Context(), in)
		got, ok := errors.AsType[*Error](err)
		if !ok || !slices.Equal(got.Fields, want) {
			t.Fatalf("got %v, want %v", err, want)
		}
	}
}

func TestValidationExactIntegerBounds(t *testing.T) {
	for _, tc := range []struct {
		name, bound string
		value       any
		want        bool
	}{
		{"gte", "9007199254740993", int64(9007199254740992), false},
		{"gt", "9007199254740992", int64(9007199254740993), true},
		{"lte", "-9007199254740993", int64(-9007199254740992), false},
		{"lt", "9223372036854775807", int64(9223372036854775806), true},
		{"gt", "18446744073709551614", uint64(18446744073709551615), true},
		{"gte", "18446744073709551615", uint64(18446744073709551614), false},
		{"lt", "2.5", int64(2), true},
		{"gt", "-0.5", uint64(0), true},
	} {
		t.Run(fmt.Sprint(tc.value, "_", tc.name, "_", tc.bound), func(t *testing.T) {
			v := reflect.ValueOf(tc.value)
			r, err := compileRule(rule{tc.name, tc.bound}, v.Type(), nil)
			if err != nil || r.matches(v) != tc.want {
				t.Fatalf("match = %t, %v, want %t", err == nil && r.matches(v), err, tc.want)
			}
		})
	}
}

func TestValidationDynamicComparability(t *testing.T) {
	type wrapped struct {
		Value any `json:"value"`
	}
	type input struct {
		Unique []wrapped `json:"unique" validate:"unique"`
		Equal  any       `json:"equal" validate:"eqfield=Other"`
		NotEq  any       `json:"not_eq" validate:"nefield=Other"`
		Other  any       `json:"other"`
	}
	app := New(channel.Key{}, App{})
	cmd := app.Command(func(context.Context, input) (NoOutput, NoErrors) { return NoOutput{}, nil })
	requireBuild(t, app)
	in := input{Unique: []wrapped{{[]int{1}}}, Equal: []int{1}, NotEq: []int{2}, Other: []int{1}}
	_, err := cmd.Call(t.Context(), in)
	got, ok := errors.AsType[*Error](err)
	if !ok || len(got.Fields) != 3 {
		t.Fatalf("got %v, want three field errors", err)
	}
	for i, want := range []string{"unique", "equal", "not_eq"} {
		if got.Fields[i].Field != want {
			t.Fatalf("fields = %v", got.Fields)
		}
	}
}

func TestSemVerPrereleaseIdentifiers(t *testing.T) {
	for version, want := range map[string]bool{
		"1.2.3-00": false, "1.2.3-a.01": false, "1.2.3-0.123": true,
		"1.2.3-00alpha.0-0+00": true, "1.2.3+000": true,
	} {
		if got := semverRule().MatchString(version); got != want {
			t.Errorf("match(%q) = %t, want %t", version, got, want)
		}
	}
}

func TestValidationRuleOverloads(t *testing.T) {
	type input struct {
		Exact    *int    `json:"exact" validate:"check"`
		Fallback *string `json:"fallback" validate:"check"`
		Number   int     `json:"number" validate:"check"`
	}
	app := New(channel.Key{}, App{})
	app.Rule("check", func(*int, string) error { return errors.New("pointer overload") })
	app.Rule("check", func(string, string) error { return errors.New("string overload") })
	app.Rule("check", func(int, string) error { return errors.New("integer overload") })
	cmd := app.Command(func(context.Context, input) (NoOutput, NoErrors) { return NoOutput{}, nil })
	requireBuild(t, app)
	n, s := 1, "x"
	_, err := cmd.Call(t.Context(), input{Exact: &n, Fallback: &s, Number: n})
	got, ok := errors.AsType[*Error](err)
	want := []FieldError{{"exact", "pointer overload"}, {"fallback", "string overload"}, {"number", "integer overload"}}
	if !ok || !slices.Equal(got.Fields, want) {
		t.Fatalf("got %v, want %v", err, want)
	}

	_, err = compileRule(rule{name: "check"}, reflect.TypeFor[bool](), app.n.rules)
	requireError(t, err, "*int, int, string")
}
