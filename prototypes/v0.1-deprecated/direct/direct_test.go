package direct

import (
	"context"
	"database/sql"
	"fmt"
	"testing"

	"github.com/gowuwu/gowuwu"
)

type App struct {
	gowuwu.App[App]
	Calls[App]
}

type Note struct {
	Text   string `validate:"required"`
	Secret string `json:"-"`
}

func add(c *gowuwu.Ctx[Note]) (string, error)   { return c.In.Text + "/" + c.In.Secret, nil }
func fails(c *gowuwu.Ctx[Note]) (string, error) { return "", sql.ErrNoRows }

// The same calls, as a channel and with app.Call.
func TestCompare(t *testing.T) {
	app := gowuwu.NewApp[App]()
	app.Add(add).Direct()
	app.Add(fails).Direct()
	hidden := app.Add(add).Name("hidden")
	if err := app.Build(); err != nil {
		t.Fatal(err)
	}
	ctx, in := context.Background(), Note{"a", "b"}
	out := func(v any, err error) string { return fmt.Sprintf("%q %v", v, err) }
	for _, x := range [][3]string{
		{"fields that JSON doesn't have", out(Do[string](ctx, app.Commands(), "add", in)), out(hidden.Call(ctx, add, in))},
		{"a private error", out(Do[string](ctx, app.Commands(), "fails", in)), out(app.Call(ctx, fails, in))},
		{"no channel", out(Do[string](ctx, app.Commands(), "hidden", in)), out(hidden.Call(ctx, add, in))},
		{"a wrong name", out(Do[string](ctx, app.Commands(), "ad", in)), "doesn't compile"},
		{"a wrong output", out(Do[int](ctx, app.Commands(), "add", in)), "doesn't compile"},
	} {
		t.Logf("%-30s channel: %-60s app.Call: %s", x[0], x[1], x[2])
	}
}
