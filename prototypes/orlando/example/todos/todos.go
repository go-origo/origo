package todos

import (
	"context"
	"fmt"
	"net/http"

	"example.com/todoapp/api"
	"example.com/todoapp/app"
	"github.com/gowuwu/gowuwu"
)

type Service struct{ Deleted []int }

func get(_ context.Context, id int) (api.Todo, error) {
	if id > 50 {
		return api.Todo{}, fmt.Errorf("db: %w", api.TodoNotFound{})
	}
	return api.Todo{ID: id, Title: "Milk"}, nil
}

func (s *Service) List(c *app.Ctx[gowuwu.NoInput]) (api.Page, gowuwu.NoErrors) {
	return api.Page{Link: "next", Todos: []api.Todo{{ID: 1, Title: "Milk"}}}, nil
}

func (s *Service) Create(c *app.Ctx[api.NewTodo]) (api.Created, gowuwu.Err3[api.TitleReserved, api.NoCredit, api.TooManyTodos]) {
	switch c.In.Title {
	case "inbox":
		return api.Created{}, api.TitleReserved{}
	case "many":
		return api.Created{}, api.TooManyTodos{Max: 500, RetryAfter: 60}
	case "paid":
		return api.Created{}, api.NoCredit{}
	}
	todo := api.Todo{ID: 1, Title: c.In.Title, By: c.Ext().MustUser().Name}
	return api.Created{Location: "/todos/1", Todo: todo}, nil
}

func (s *Service) Get(c *app.Ctx[api.TodoID]) (api.Todo, gowuwu.Err[api.TodoNotFound]) {
	return get(c, c.In.ID)
}

func (s *Service) Put(c *app.Ctx[api.EditTodo]) (api.Saved, gowuwu.NoErrors) {
	out := api.Saved{Todo: api.Todo{ID: c.In.ID, Title: c.In.Title}}
	switch c.In.ID {
	case 2:
		out.Status = 201
	case 3:
		out.Status = 202 // not in the tag
	}
	return out, nil
}

func (s *Service) Archive(c *app.Ctx[api.TodoID]) (api.Todo, gowuwu.Err3[api.TodoNotFound, api.AlreadyArchived, api.TodoLocked]) {
	if c.In.ID == 9 {
		return api.Todo{}, api.AlreadyArchived{}
	}
	return get(c, c.In.ID)
}

func (s *Service) Delete(c *app.Ctx[api.DeleteTodo]) (gowuwu.NoOutput, gowuwu.Err[api.TodoNotFound]) {
	s.Deleted = append(s.Deleted, c.In.ID)
	return nil, nil
}

func (s *Service) Export(c *app.Ctx[gowuwu.NoInput]) (api.CSV, gowuwu.NoErrors) {
	return api.CSV{Data: []byte("1,Milk\n")}, nil
}

func (s *Service) Logout(c *app.Ctx[gowuwu.NoInput]) (api.LoggedOut, gowuwu.NoErrors) {
	return api.LoggedOut{Session: http.Cookie{Name: "session", Value: "SECRET", MaxAge: -1}}, nil
}

func (s *Service) Sweep(c *app.Ctx[gowuwu.NoInput]) (int, gowuwu.NoErrors) {
	return 0, api.NoCredit{} // not declared
}
