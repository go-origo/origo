package other

import (
	"context"

	"github.com/gowuwu/gowuwu"
)

type None = gowuwu.NoInput

type Shop struct{ Name string }

func (s *Shop) Title(c *gowuwu.Ctx[None]) (string, error) { return s.Name, nil }

func Top(c *gowuwu.Ctx[None]) (string, error) { return "top", nil }

// Call is called from another package than Add.
func Call(ctx context.Context, app *gowuwu.Group, s *Shop) (string, error) {
	return app.Call(ctx, s.Title, nil)
}
func CallTop(ctx context.Context, app *gowuwu.Group) (string, error) {
	return app.Call(ctx, Top, nil)
}
