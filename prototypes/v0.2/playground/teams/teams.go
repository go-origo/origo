// Package teams shows a rule with an input: member reads {team} from the path, and the command
// starts from the same value.
package teams

import (
	"slices"

	"example.com/playground/app"
	"example.com/playground/store"
	"github.com/gowuwu/gowuwu"
)

type TeamCommands interface {
	Todos(c *app.Ctx[Team]) ([]store.Todo, gowuwu.NoErrors)
}

type Service struct{ db *store.Store }

func New(db *store.Store) TeamCommands { return &Service{db} }

// Team is the input of the rule and of the command. A field with the same name starts from the
// same value, so the rule can't check one team while the command reads another.
type Team struct {
	Team string `http:"path=team" validate:"required"`
}

type NotAMember struct{ gowuwu.Forbidden[NotAMember] }

// Member is a rule: it runs on every channel and with Call, after SignedIn.
func Member(c *app.Ctx[Team], next gowuwu.Next) error {
	if !slices.Contains(c.Ext().MustUser().Teams, c.In.Team) {
		return NotAMember{}
	}
	return next(c)
}

func (s *Service) Todos(c *app.Ctx[Team]) (out []store.Todo, err gowuwu.NoErrors) {
	out = []store.Todo{}
	e := s.db.View(func(all []store.Todo) {
		for _, t := range all {
			if t.Team == c.In.Team {
				out = append(out, t)
			}
		}
	})
	return out, e
}
