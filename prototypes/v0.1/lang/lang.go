// Package lang gives every command the caller's language.
package lang

import (
	"cmp"
	"context"

	"github.com/gowuwu/gowuwu"
)

type Langs[S any] struct{ gowuwu.Ext[S] }

// Lang is c.Ext().Lang().
func (l Langs[S]) Lang() string { return Of(l.Ctx()) }

// Of is Lang for code that only has a context.
func Of(ctx context.Context) string { l, _ := lang.Get(ctx); return l }

// With sets the language, for app.Call and for tests.
func With(ctx context.Context, l string) context.Context { return lang.With(ctx, l) }

var lang = gowuwu.NewValue(func(c *gowuwu.Call) (string, error) {
	return cmp.Or(c.Meta("Accept-Language"), "en"), nil
})
