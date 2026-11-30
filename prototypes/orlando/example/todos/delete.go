package todos

import (
	"example.com/todoapp/app"
	"github.com/gowuwu/gowuwu"
	"github.com/gowuwu/gowuwu/cli"
)

type DeleteTodo struct {
	ID int `validate:"required,max=100"`
}

func (in *DeleteTodo) CLI(a *cli.Args) error {
	a.Confirm("Delete todo %d?", in.ID)
	return nil
}

func (s *Service) Delete(c *app.Ctx[DeleteTodo]) (gowuwu.NoOutput, gowuwu.Err[TodoNotFound]) {
	s.Deleted = append(s.Deleted, c.In.ID)
	return nil, nil
}
