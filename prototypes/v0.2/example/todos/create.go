package todos

import (
	"context"
	"strings"

	"example.com/todoapp/app"
	"github.com/gowuwu/gowuwu"
)

type NewTodo struct {
	Title string `validate:"required,max=100"`
}

func (in *NewTodo) InTransform(context.Context) error {
	in.Title = strings.TrimSpace(in.Title)
	return nil
}

type Created struct {
	Status   int    `http:"status=201"`
	Location string `http:"header=Location"`
	Todo     `result:"*"`
}

type TitleReserved struct{ gowuwu.Invalid[TitleReserved] }

type NoCredit struct {
	gowuwu.Fail[NoCredit] `status:"402" message:"no credit left"`
}

type TooManyTodos struct {
	gowuwu.Limited[TooManyTodos]
	RetryAfter int `http:"header=Retry-After"`
	Max        int
}

func (s *Service) Create(c *app.Ctx[NewTodo]) (Created, gowuwu.Err3[TitleReserved, NoCredit, TooManyTodos]) {
	switch c.In.Title {
	case "inbox":
		return Created{}, TitleReserved{}
	case "many":
		return Created{}, TooManyTodos{Max: 500, RetryAfter: 60}
	case "paid":
		return Created{}, NoCredit{}
	}
	todo := Todo{ID: 1, Title: c.In.Title, By: c.Ext().MustUser().Name}
	return Created{Location: "/todos/1", Todo: todo}, nil
}
