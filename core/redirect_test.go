package core

import (
	"context"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func TestRedirectOutputPlan(t *testing.T) {
	type login struct {
		Redirect
		Cookie http.Cookie `http:"header=Set-Cookie"`
	}
	type redirect = Redirect
	type unexported struct{ redirect }
	type page struct {
		Redirect
		Note string `result:"*"`
	}
	r := Redirect{URL: "https://example.com/a", Status: 303}
	for _, tc := range []struct {
		out     any
		result  any
		headers int
		only    bool
	}{
		{r, r.URL, 1, true},
		{login{Redirect: r}, r.URL, 2, true},
		{unexported{r}, r.URL, 1, true},
		{page{Redirect: r, Note: "moved"}, "moved", 1, false},
	} {
		plan := readOutputType(reflect.TypeOf(tc.out))
		if plan.err != nil {
			t.Fatalf("%T: %v", tc.out, plan.err)
		}
		if plan.Of(tc.out) != tc.result || plan.HeaderOnly != tc.only || plan.Result != reflect.TypeFor[string]() ||
			plan.Status(tc.out) != 303 || !slices.Equal(plan.Statuses, []int{302, 303}) || len(plan.Headers) != tc.headers {
			t.Errorf("%T: result %v, plan %+v", tc.out, plan.Of(tc.out), plan)
		}
	}
	type mixed struct {
		Redirect
		Secret string
	}
	if plan := readOutputType(reflect.TypeFor[mixed]()); plan.err == nil || !strings.Contains(plan.err.Error(), "Secret has no tag") {
		t.Fatalf("an untagged field beside a Redirect: %v", plan.err)
	}
}

func TestRedirectURL(t *testing.T) {
	type in struct {
		URL string `json:"url"`
	}
	type embedded struct {
		Redirect
		Cookie http.Cookie `http:"header=Set-Cookie"`
	}
	type redirect = Redirect
	type unexported struct {
		redirect
		Cookie http.Cookie `http:"header=Set-Cookie"`
	}
	app := New(App{})
	cmd := app.Command(func(_ context.Context, in in) (Redirect, NoErrors) { return Redirect{URL: in.URL}, nil })
	nested := app.Command(func(_ context.Context, in in) (embedded, NoErrors) {
		return embedded{Redirect: Redirect{URL: in.URL}}, nil
	})
	alias := app.Command(func(_ context.Context, in in) (unexported, NoErrors) {
		return unexported{redirect: Redirect{URL: in.URL}}, nil
	})
	requireBuild(t, app)
	for _, tc := range []struct {
		url string
		ok  bool
	}{
		{"https://example.com", true},
		{"http://localhost:5173/a?b=c&token=hunter2#d", true},
		{"HTTPS://example.com/é", true},
		{"", false},
		{"/hunter2", false},
		{"//example.com/hunter2", false},
		{"https:///hunter2", false},
		{"https:hunter2", false},
		{"javascript:alert(1)", false},
		{"data:text/html,hunter2", false},
		{"ftp://example.com/hunter2", false},
		{"https://example.com/hunter2\r\nSet-Cookie: a=b", false},
		{"https://example.com/hunter2\x00", false},
		{"https://example.com/hunter2\u0085", false},
	} {
		_, err := cmd.Call(t.Context(), in{tc.url})
		_, nestedErr := nested.Call(t.Context(), in{tc.url})
		_, aliasErr := alias.Call(t.Context(), in{tc.url})
		for _, err := range []error{err, nestedErr, aliasErr} {
			if (err == nil) != tc.ok || err != nil && strings.Contains(err.Error(), "hunter2") {
				t.Errorf("%q: %v, want ok %t without the URL", tc.url, err, tc.ok)
			}
		}
	}
}
