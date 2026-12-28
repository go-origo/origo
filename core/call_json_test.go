package core

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/go-origo/origo/internal/channel"
)

type callJSONIn struct {
	Title string `json:"title" validate:"required"`
	By    string `ext:"user"`
}

type callJSONOut struct {
	Title, By string
}

func TestCallJSON(t *testing.T) {
	app := New(App{}, &testChannel{name: "http"})
	var order []string
	app.Resolver("user", func(context.Context, NoInput) (string, NoErrors) { return "ada", nil })
	create := app.With(func(ctx context.Context, _ NoInput, next Next) NoErrors {
		order = append(order, "middleware")
		return next(ctx)
	}).Command(func(_ context.Context, in callJSONIn) (callJSONOut, NoErrors) {
		order = append(order, "command")
		return callJSONOut(in), nil
	})
	nums := app.Stream(func(_ context.Context, in struct {
		N int `json:"n"`
	}, s *Stream[int]) NoErrors {
		for i := range in.N {
			_ = s.Send(i)
		}
		return nil
	})
	app.HTTP("GET /raw").Handler(http.NotFoundHandler())
	requireBuild(t, app)
	ctx := context.Background()

	out, err := create.Info().CallJSON(channel.Key{}, ctx, []byte(`{"title":"x"}`), nil, nil)
	if err != nil || out.(callJSONOut) != (callJSONOut{"x", "ada"}) || strings.Join(order, ",") != "middleware,command" {
		t.Fatalf("CallJSON = %v, %v (order %v)", out, err, order)
	}
	for _, tc := range []struct{ data, msg string }{
		{`{"title":"x","by":"eve"}`, "unknown"}, // an ext field is never input
		{`{"title":1}`, "not valid JSON"},       // wrong type
		{`[]`, "not valid JSON"},                // not an object
		{``, "title"},                           // the zero input fails validation
		{`{"title":""}`, "title"},
	} {
		_, err := create.Info().CallJSON(channel.Key{}, ctx, []byte(tc.data), nil, nil)
		var e *Error
		if !errors.As(err, &e) || e.Base() != CategoryInvalid || !strings.Contains(strings.ToLower(err.Error()), strings.ToLower(tc.msg)) {
			t.Errorf("CallJSON(%s) = %v, want an invalid error about %q", tc.data, err, tc.msg)
		}
	}

	var items []int
	out, err = nums.Info().CallJSON(channel.Key{}, ctx, []byte(`{"n":3}`), func(v any) error {
		items = append(items, v.(int))
		return nil
	}, nil)
	if err != nil || out != nil || len(items) != 3 || items[2] != 2 {
		t.Fatalf("stream CallJSON = %v, %v, items %v", out, err, items)
	}
	if _, err := nums.Info().CallJSON(channel.Key{}, ctx, nil, nil, nil); err == nil {
		t.Fatal("stream CallJSON without item succeeded")
	}
	raw := app.n.cmds[len(app.n.cmds)-1]
	if _, err := raw.CallJSON(channel.Key{}, ctx, nil, nil, nil); err == nil || !strings.Contains(err.Error(), "raw handler") {
		t.Fatalf("raw CallJSON = %v", err)
	}
	var prompts []string
	refused := errors.New("refused")
	for _, answer := range []error{refused, nil} {
		order = nil
		_, err := create.Info().CallJSON(channel.Key{}, ctx, []byte(`{"title":"x"}`), nil, func(p string) error {
			prompts = append(prompts, p)
			return answer
		})
		if !errors.Is(err, answer) || answer == nil && strings.Join(order, ",") != "middleware,command" || answer != nil && slices.Contains(order, "command") {
			t.Errorf("confirm %v: %v (order %v)", answer, err, order)
		}
	}
	if len(prompts) != 2 || prompts[0] != "" {
		t.Errorf("prompts = %q", prompts)
	}
	var none *Info
	if _, err := none.CallJSON(channel.Key{}, ctx, nil, nil, nil); err == nil {
		t.Fatal("nil Info CallJSON succeeded")
	}
}

type callJSONGone struct{ NotFound[callJSONGone] }

func (callJSONGone) Error() string { return "no such order" }

func TestInfoPublic(t *testing.T) {
	var reported []error
	app := New(App{}, &testChannel{name: "http"})
	app.n.values = map[any]any{channel.ReportersKey{}: channel.Reporters{Report: []func(context.Context, error){
		func(_ context.Context, err error) { reported = append(reported, err) },
	}}}
	secret := errors.New("secret of the database")
	find := app.Command(func(_ context.Context, in struct {
		Gone bool `json:"gone"`
	}) (NoOutput, Err[callJSONGone]) {
		if in.Gone {
			return NoOutput{}, callJSONGone{}
		}
		return NoOutput{}, secret
	}).Info()
	requireBuild(t, app)
	call := func(data string) string {
		_, err := find.CallJSON(channel.Key{}, t.Context(), []byte(data), nil, nil)
		return find.Public(channel.Key{}, t.Context(), err).Error()
	}
	if got := call(`{"gone":true}`); !strings.Contains(got, "no such order") || len(reported) != 0 {
		t.Errorf("declared error = %q, reported %v", got, reported)
	}
	if got := call(`{}`); strings.Contains(got, "secret") || len(reported) != 1 || !errors.Is(reported[0], secret) {
		t.Errorf("internal error = %q, reported %v", got, reported)
	}
}
