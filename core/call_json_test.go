package core

import (
	"context"
	"errors"
	"net/http"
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

	out, err := create.Info().CallJSON(channel.Key{}, ctx, []byte(`{"title":"x"}`), nil)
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
		_, err := create.Info().CallJSON(channel.Key{}, ctx, []byte(tc.data), nil)
		var e *Error
		if !errors.As(err, &e) || e.Base() != CategoryInvalid || !strings.Contains(strings.ToLower(err.Error()), strings.ToLower(tc.msg)) {
			t.Errorf("CallJSON(%s) = %v, want an invalid error about %q", tc.data, err, tc.msg)
		}
	}

	var items []int
	out, err = nums.Info().CallJSON(channel.Key{}, ctx, []byte(`{"n":3}`), func(v any) error {
		items = append(items, v.(int))
		return nil
	})
	if err != nil || out != nil || len(items) != 3 || items[2] != 2 {
		t.Fatalf("stream CallJSON = %v, %v, items %v", out, err, items)
	}
	if _, err := nums.Info().CallJSON(channel.Key{}, ctx, nil, nil); err == nil {
		t.Fatal("stream CallJSON without item succeeded")
	}
	raw := app.n.cmds[len(app.n.cmds)-1]
	if _, err := raw.CallJSON(channel.Key{}, ctx, nil, nil); err == nil || !strings.Contains(err.Error(), "raw handler") {
		t.Fatalf("raw CallJSON = %v", err)
	}
	var none *Info
	if _, err := none.CallJSON(channel.Key{}, ctx, nil, nil); err == nil {
		t.Fatal("nil Info CallJSON succeeded")
	}
}
