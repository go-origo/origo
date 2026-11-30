package todos

import (
	"example.com/todoapp/app"
	"github.com/gowuwu/gowuwu"
)

func (s *Service) Sweep(c *app.Ctx[gowuwu.NoInput]) (int, gowuwu.NoErrors) {
	return 0, NoCredit{} // not declared
}
