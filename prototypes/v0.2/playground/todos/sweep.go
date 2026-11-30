package todos

import (
	"slices"

	"example.com/playground/app"
	"github.com/gowuwu/gowuwu"
)

type Swept struct{ Removed int }

// Sweep deletes the archived todos. Cron runs it: it has no input, so nothing blocks the start.
func (s *Service) Sweep(c *app.Ctx[gowuwu.NoInput]) (out Swept, err gowuwu.NoErrors) {
	e := s.db.Change(func(all *[]Todo, _ func() int) error {
		before := len(*all)
		*all = slices.DeleteFunc(*all, func(t Todo) bool { return t.Archived })
		out.Removed = before - len(*all)
		return nil
	})
	return out, e
}
