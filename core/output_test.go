package core

import (
	"context"
	"encoding/json/jsontext"
	"net/http"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/go-origo/origo/internal/channel"
)

type TestPayload struct {
	ID int `json:"id"`
}

func TestOutputPlan(t *testing.T) {
	type output struct {
		TestPayload `result:"*"`
		Status      int            `http:"status=201,202"`
		Location    string         `http:"header=Location"`
		Cookie      http.Cookie    `http:"header=Set-Cookie"`
		CookiePtr   *http.Cookie   `http:"header=Set-Cookie"`
		Cookies     []http.Cookie  `http:"header=Set-Cookie"`
		CookiePtrs  []*http.Cookie `http:"header=Set-Cookie"`
		Other       []string       `http:"header=X-Other"`
	}
	app := New(channel.Key{}, App{})
	app.Command(func(context.Context, NoInput) (output, NoErrors) { return output{}, nil })
	app.Command(func(context.Context, NoInput) (TestPayload, NoErrors) { return TestPayload{}, nil })
	app.Command(emptyCommand)
	requireBuild(t, app)
	cmds := app.Commands()
	plan := cmds[0].Output()
	value := output{TestPayload: TestPayload{5}, Status: 202, Location: "/items/5"}
	if plan.Result != reflect.TypeFor[TestPayload]() || plan.Of(value) != (TestPayload{5}) {
		t.Fatalf("result = %v, %v", plan.Result, plan.Of(value))
	}
	if plan.Status(value) != 202 || plan.Status(output{}) != 0 || !slices.Equal(plan.Statuses, []int{201, 202}) {
		t.Fatalf("status plan %+v", plan)
	}
	if len(plan.Headers) != 6 || plan.Headers[0].Name != "Location" || plan.Value(value, plan.Headers[0]).String() != "/items/5" {
		t.Fatalf("headers %+v", plan.Headers)
	}
	if plain := cmds[1].Output(); plain.Of(TestPayload{7}) != (TestPayload{7}) || plain.Status(nil) != 0 {
		t.Fatalf("unexpected untagged output plan %+v", plain)
	}
	if cmds[2].Output().Result != nil {
		t.Fatal("NoOutput has a result schema")
	}
}

func TestOutputPlanRejections(t *testing.T) {
	type pointer struct{ *TestPayload }
	type mixed struct {
		Location string `http:"header=Location"`
		Secret   string
	}
	type invalidHeader struct {
		Value map[string]string `http:"header=X-Map"`
	}
	type invalidRetry struct {
		Value time.Duration `http:"header=Retry-After"`
	}
	type nested struct {
		Items []mixed
	}
	app := New(channel.Key{}, App{})
	app.Command(func(context.Context, NoInput) (pointer, NoErrors) { return pointer{}, nil })
	app.Command(func(context.Context, NoInput) (mixed, NoErrors) { return mixed{}, nil })
	app.Command(func(context.Context, NoInput) (invalidHeader, NoErrors) { return invalidHeader{}, nil })
	app.Command(func(context.Context, NoInput) (invalidRetry, NoErrors) { return invalidRetry{}, nil })
	app.Command(func(context.Context, NoInput) (nested, NoErrors) { return nested{}, nil })
	err := app.Build()
	for _, want := range []string{"embed output fields by value", "Secret has no tag", "cannot be written as HTTP header", `"Retry-After"`, "tags of a reply inside"} {
		requireError(t, err, want)
	}
}

type ptrOnlyJSON struct{ V int }

func (p *ptrOnlyJSON) MarshalJSON() ([]byte, error) { return []byte(`"ptr"`), nil }

type ptrOnlyJSONTo struct{ V int }

func (p *ptrOnlyJSONTo) MarshalJSONTo(enc *jsontext.Encoder) error {
	return enc.WriteToken(jsontext.String("ptrTo"))
}

type ptrOnlyText struct{ V int }

func (p *ptrOnlyText) MarshalText() ([]byte, error) { return []byte("txt"), nil }

type valJSON struct{ V int }

func (v valJSON) MarshalJSON() ([]byte, error) { return []byte(`"val"`), nil }

func TestOutputCanPtr(t *testing.T) {
	type withPtrField struct {
		A ptrOnlyJSON `json:"a"`
	}
	type withPtrToArr struct {
		A [2]ptrOnlyJSONTo `json:"a"`
	}
	type withPtrText struct {
		A ptrOnlyText `json:"a"`
	}
	type withValJSON struct {
		A valJSON `json:"a"`
	}
	type withSlicePtrOnly struct {
		A []ptrOnlyJSON `json:"a"`
	}
	for _, tc := range []struct {
		name string
		typ  reflect.Type
		want bool
	}{
		{"plain_struct", reflect.TypeFor[TestPayload](), true},
		{"bool", reflect.TypeFor[bool](), true},
		{"val_marshaler", reflect.TypeFor[withValJSON](), true},
		{"slice_of_ptr_marshaler", reflect.TypeFor[withSlicePtrOnly](), true},
		{"no_output", reflect.TypeFor[NoOutput](), false},
		{"pointer", reflect.TypeFor[*TestPayload](), false},
		{"interface", reflect.TypeFor[any](), false},
		{"ptr_json", reflect.TypeFor[ptrOnlyJSON](), false},
		{"struct_ptr_json", reflect.TypeFor[withPtrField](), false},
		{"array_ptr_jsonto", reflect.TypeFor[withPtrToArr](), false},
		{"struct_ptr_text", reflect.TypeFor[withPtrText](), false},
	} {
		out := readOutputType(tc.typ)
		if out.canPtr != tc.want {
			t.Errorf("%s: canPtr = %t, want %t", tc.name, out.canPtr, tc.want)
		}
	}
}
