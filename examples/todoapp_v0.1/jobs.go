package main

import (
	"time"

	"github.com/gowuwu/gowuwu/app"
)

func (t *Todos) Remind(c *app.Ctx[app.NoInput]) error {
	for _, todo := range t.db.Overdue(c, time.Now()) {
		c.Log().Info("reminder", "owner", todo.Owner, "todo", todo.ID, "due", todo.Due)
	}
	return nil
}
