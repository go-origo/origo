package gowuwu

import (
	"context"
	"net/http"
	"reflect"
	"slices"
	"testing"
	"time"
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
	app := New(App{})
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
	app := New(App{})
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
