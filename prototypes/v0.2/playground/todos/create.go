package todos

import (
	"context"
	"fmt"
	"strings"

	"example.com/playground/app"
	"example.com/playground/store"
	"github.com/gowuwu/gowuwu"
)

type NewTodo struct {
	Title string `validate:"required,max=100"`
	Team  string `validate:"max=20"`
}

// InTransform runs before the validation, on every channel and with Call.
func (in *NewTodo) InTransform(context.Context) error {
	in.Title = strings.TrimSpace(in.Title)
	in.Team = strings.ToLower(strings.TrimSpace(in.Team))
	return nil
}

// Created is a 201 with a Location header. Todo is the result, so created.Title still works.
type Created struct {
	Status   int    `http:"status=201"`
	Location string `http:"header=Location"`
	Todo     `result:"*"`
}

type TitleReserved struct{ gowuwu.Invalid[TitleReserved] }

type NoCredit struct {
	gowuwu.Fail[NoCredit] `status:"402" message:"titles that start with $ need credit"`
}

// TooManyTodos is an error with data: Retry-After is a header, Max goes in the body.
type TooManyTodos struct {
	gowuwu.Limited[TooManyTodos]
	RetryAfter int `http:"header=Retry-After"`
	Max        int
}

const maxPerUser = 20

func (s *Service) Create(c *app.Ctx[NewTodo]) (out Created, err gowuwu.Err3[TitleReserved, NoCredit, TooManyTodos]) {
	switch {
	case strings.EqualFold(c.In.Title, "inbox"):
		return out, TitleReserved{}
	case strings.HasPrefix(c.In.Title, "$"):
		return out, NoCredit{}
	}
	by := c.Ext().MustUser().Name
	e := s.db.Change(func(all *[]Todo, next func() int) error {
		mine := 0
		for _, t := range *all {
			if t.By == by && !t.Archived {
				mine++
			}
		}
		if mine >= maxPerUser {
			return TooManyTodos{RetryAfter: 60, Max: maxPerUser}
		}
		out.Todo = store.Todo{ID: next(), Title: c.In.Title, By: by, Team: c.In.Team}
		*all = append(*all, out.Todo)
		return nil
	})
	out.Location = fmt.Sprintf("/todos/%d", out.ID)
	return out, e
}
