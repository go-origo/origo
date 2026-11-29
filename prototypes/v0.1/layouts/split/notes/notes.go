// Package notes can be used in any app. It knows auth, but no App.
package notes

import (
	"example.com/auth"
	"github.com/gowuwu/gowuwu"
)

type NewNote struct {
	Text string `validate:"required"`
}

func Create(c *gowuwu.Ctx[NewNote]) (string, error) {
	return c.In.Text + " by " + auth.MustUser(c).Name, nil
}
