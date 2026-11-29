// Package audit is a reusable package with its own command. It doesn't know the user's App.
package audit

import (
	"context"

	"example.com/auth"
	"example.com/lang"
	"github.com/gowuwu/gowuwu"
)

// Label depends on two other values. MustUser works here too: it becomes this value's error.
var Label = gowuwu.NewValue(func(c *gowuwu.Call) (string, error) {
	return auth.MustUser(c).Name + "@" + lang.Of(c), nil
})

// WhoAmI is a ready-made command.
func WhoAmI(c *gowuwu.Ctx[gowuwu.NoInput]) (string, error) { return Label.Get(c) }

// Line is code that has only a context.Context, such as a database or a log handler.
func Line(ctx context.Context) string { s, _ := Label.Get(ctx); return s }
