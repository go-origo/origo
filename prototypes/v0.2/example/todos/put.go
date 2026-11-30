package todos

import (
	"example.com/todoapp/app"
	"github.com/gowuwu/gowuwu"
)

type EditTodo struct {
	TodoID
	Title string `validate:"required,max=100"`
}

type Saved struct {
	Status int `http:"status=200,201"`
	Todo   `result:"*"`
}

func (s *Service) Put(c *app.Ctx[EditTodo]) (Saved, gowuwu.NoErrors) {
	out := Saved{Todo: Todo{ID: c.In.ID, Title: c.In.Title}}
	switch c.In.ID {
	case 2:
		out.Status = 201
	case 3:
		out.Status = 202 // not in the tag
	}
	return out, nil
}
