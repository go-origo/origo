package todos

import (
	"slices"

	"example.com/playground/app"
	"example.com/playground/store"
	"github.com/gowuwu/gowuwu"
	"github.com/gowuwu/gowuwu/cli"
)

type DeleteTodo struct {
	ID int `validate:"required"`
}

// CLI is the method of a channel: it only prepares the question. The CLI asks it once the
// input is valid, and --yes skips it.
func (in *DeleteTodo) CLI(a *cli.Args) error {
	a.Confirm("Delete todo %d?", in.ID)
	return nil
}

// Delete has no output: on HTTP it is a 204.
func (s *Service) Delete(c *app.Ctx[DeleteTodo]) (gowuwu.NoOutput, gowuwu.Err[TodoNotFound]) {
	return nil, s.db.Change(func(all *[]Todo, _ func() int) error {
		i := store.Index(*all, c.In.ID)
		if i < 0 {
			return TodoNotFound{}
		}
		*all = slices.Delete(*all, i, i+1)
		return nil
	})
}
