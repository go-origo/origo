package todos

import (
	"example.com/playground/app"
	"example.com/playground/store"
	"github.com/gowuwu/gowuwu"
)

// EditTodo embeds TodoID: ID comes from {id}, Title from the body.
type EditTodo struct {
	TodoID
	Title string `validate:"required,max=100"`
}

// Saved lists two statuses. Zero means the first one, and the command can choose the other.
type Saved struct {
	Status int `http:"status=200,201"`
	Todo   `result:"*"`
}

// Put changes a todo, or creates it with that ID.
func (s *Service) Put(c *app.Ctx[EditTodo]) (out Saved, err gowuwu.NoErrors) {
	by := c.Ext().MustUser().Name
	e := s.db.Change(func(all *[]Todo, _ func() int) error {
		if i := store.Index(*all, c.In.ID); i >= 0 {
			(*all)[i].Title = c.In.Title
			out.Todo = (*all)[i]
			return nil
		}
		out.Status, out.Todo = 201, Todo{ID: c.In.ID, Title: c.In.Title, By: by}
		*all = append(*all, out.Todo)
		return nil
	})
	return out, e
}
