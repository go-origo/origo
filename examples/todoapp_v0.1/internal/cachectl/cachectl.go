package cachectl

import (
	"fmt"

	"github.com/gowuwu/gowuwu/app"
	"github.com/gowuwu/gowuwu/channel"
)

func NoStore() *app.Plugin {
	return MaxAge(0)
}

func MaxAge(seconds int) *app.Plugin {
	value := "no-store"
	if seconds > 0 {
		value = fmt.Sprintf("public, max-age=%d", seconds)
	}
	return &app.Plugin{
		Name:     "cachectl",
		Channels: []channel.Kind{channel.HTTP},
		Around: func(c *app.Context, next func(*app.Context) error) error {
			if h := c.ResponseHeader(); h != nil {
				h.Set("Cache-Control", value)
			}
			return next(c)
		},
	}
}
