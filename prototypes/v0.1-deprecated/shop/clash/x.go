package clash

import (
	"example.com/lang"
	"github.com/gowuwu/gowuwu"
	"github.com/gowuwu/gowuwu/web"
	"shop/clash/other"
)

type OtherLangs[S any] = other.Langs[S] // both types are called Langs

type App struct {
	gowuwu.App[App]
	web.Routes[App]
	lang.Langs[App]
	OtherLangs[App]
}

func (a App) Lang() string { return a.Langs.Lang() } // both values are called Lang

func x(c *gowuwu.AppCtx[App, gowuwu.NoInput]) (string, error) {
	return c.Ext().Lang() + c.Ext().OtherLangs.Lang(), nil
}
