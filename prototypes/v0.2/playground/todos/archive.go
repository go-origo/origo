package todos

import (
	"example.com/playground/app"
	"example.com/playground/store"
	"github.com/gowuwu/gowuwu"
)

type AlreadyArchived struct {
	gowuwu.Conflict[AlreadyArchived]
}

// Archive has two errors, both in its signature, so both are in OpenAPI.
func (s *Service) Archive(c *app.Ctx[TodoID]) (out Todo, err gowuwu.Err2[TodoNotFound, AlreadyArchived]) {
	e := s.db.Change(func(all *[]Todo, _ func() int) error {
		i := store.Index(*all, c.In.ID)
		switch {
		case i < 0:
			return TodoNotFound{}
		case (*all)[i].Archived:
			return AlreadyArchived{}
		}
		(*all)[i].Archived = true
		out = (*all)[i]
		return nil
	})
	return out, e
}
