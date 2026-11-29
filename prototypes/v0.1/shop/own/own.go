package own

import (
	"cmp"

	"example.com/lang"
	"github.com/gowuwu/gowuwu"
)

type App struct {
	gowuwu.App[App]
	lang.Langs[App]
}

type Ctx[In any] = gowuwu.AppCtx[App, In]

// The app's own value, without an extension.
var plan = gowuwu.NewValue(func(c *gowuwu.Call) (string, error) {
	return cmp.Or(c.Meta("X-Plan"), "free"), nil
})

func (a App) Plan() string {
	p, _ := plan.Get(a.App.Ctx()) // App., because Langs has a Ctx too
	return p
}

func show(c *Ctx[gowuwu.NoInput]) (string, error) { return c.Ext().Plan(), nil }
