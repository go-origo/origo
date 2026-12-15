package core

import (
	"context"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

func stepsAudit(ctx context.Context, _ NoInput, next Next) NoErrors { return next(ctx) }

func stepsTrace(ctx context.Context, _ NoInput) (context.Context, NoErrors) { return ctx, nil }

func stepsUser(context.Context, NoInput) (string, NoErrors) { return "ada", nil }

func TestViewSteps(t *testing.T) {
	app := New(App{}, &testChannel{name: "http"}, &testChannel{name: "cli"})
	app.Resolver("user", stepsUser)
	app.Decorate("region", "eu")
	cmd := app.HTTP("GET /x").CLI("x").
		Before(stepsTrace).
		With(stepsAudit).
		WithHTTP(func(ctx context.Context, _ NoInput, next Next) NoErrors { return next(ctx) }).
		Timeout(time.Second).
		Command(func(context.Context, struct {
			User   string `ext:"user"`
			Region string `ext:"region"`
		}) (NoOutput, NoErrors) {
			return NoOutput{}, nil
		})
	requireBuild(t, app)
	show := func(ch string) []string {
		v, ok := cmd.Info().For(ch)
		if !ok {
			t.Fatalf("no view %q", ch)
		}
		var out []string
		for _, s := range v.Steps() {
			name := s.Func[strings.LastIndexByte(s.Func, '.')+1:]
			out = append(out, strings.Join(strings.Fields(string(s.Kind)+" "+name+" "+s.Channel+" "+s.Ext), " "))
			if !strings.HasPrefix(s.At, "steps_test.go:") {
				t.Errorf("%+v: At %q", s, s.At)
			}
		}
		return out
	}
	want := []string{"before stepsTrace", "with stepsAudit", "with http", "timeout 1s", "resolver region", "resolver stepsUser user"}
	if got := show("http"); !slices.Equal(got, want) {
		t.Errorf("http steps = %q, want %q", got, want)
	}
	if got := show("cli"); !slices.Equal(got, slices.Delete(slices.Clone(want), 2, 3)) {
		t.Errorf("cli steps = %q", got)
	}
}

// Two resolvers of one ext name whose types print alike (billing/model.User,
// auth/model.User) must still sort the same way on every run.
func TestStepsTypeID(t *testing.T) {
	type User struct{}
	for _, tc := range []struct {
		t    reflect.Type
		want string
	}{
		{reflect.TypeFor[User](), "github.com/go-origo/origo/core.User"},
		{reflect.TypeFor[*User](), "*github.com/go-origo/origo/core.User"},
		{reflect.TypeFor[time.Time](), "time.Time"},
		{reflect.TypeFor[[]string](), "[]string"},
	} {
		if got := typeID(tc.t); got != tc.want {
			t.Errorf("typeID(%v) = %q, want %q", tc.t, got, tc.want)
		}
	}
}
