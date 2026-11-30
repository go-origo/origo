package todos

import (
	"example.com/todoapp/app"
	"github.com/gowuwu/gowuwu"
)

type AlreadyArchived struct {
	gowuwu.Conflict[AlreadyArchived]
}

type TodoLocked struct{ gowuwu.Conflict[TodoLocked] }

func (s *Service) Archive(c *app.Ctx[TodoID]) (Todo, gowuwu.Err3[TodoNotFound, AlreadyArchived, TodoLocked]) {
	if c.In.ID == 9 {
		return Todo{}, AlreadyArchived{}
	}
	return find(c, c.In.ID)
}
