// Package todos has everything about todos. This file has what more than one command uses, and
// the smallest commands. Each other command has a file, with its input, output and errors.
package todos

import (
	"context"
	"fmt"

	"example.com/todoapp/app"
	"github.com/gowuwu/gowuwu"
)

type TodoCommands interface {
	List(c *app.Ctx[gowuwu.NoInput]) (Page, gowuwu.NoErrors)
	Create(c *app.Ctx[NewTodo]) (Created, gowuwu.Err3[TitleReserved, NoCredit, TooManyTodos])
	Get(c *app.Ctx[TodoID]) (Todo, gowuwu.Err[TodoNotFound])
	Put(c *app.Ctx[EditTodo]) (Saved, gowuwu.NoErrors)
	Archive(c *app.Ctx[TodoID]) (Todo, gowuwu.Err3[TodoNotFound, AlreadyArchived, TodoLocked])
	Delete(c *app.Ctx[DeleteTodo]) (gowuwu.NoOutput, gowuwu.Err[TodoNotFound])
	Export(c *app.Ctx[gowuwu.NoInput]) (CSV, gowuwu.NoErrors)
	Logout(c *app.Ctx[gowuwu.NoInput]) (LoggedOut, gowuwu.NoErrors)
	Sweep(c *app.Ctx[gowuwu.NoInput]) (int, gowuwu.NoErrors)
}

type Service struct{ Deleted []int }

// New returns the interface: if a command is missing, it doesn't compile.
func New() TodoCommands { return &Service{} }

type Todo struct {
	ID    int
	Title string
	By    string
}

type TodoID struct {
	ID int `validate:"required"`
}

type TodoNotFound struct{ gowuwu.NotFound[TodoNotFound] }

func find(_ context.Context, id int) (Todo, error) {
	if id > 50 {
		return Todo{}, fmt.Errorf("db: %w", TodoNotFound{})
	}
	return Todo{ID: id, Title: "Milk"}, nil
}

type Page struct {
	Link  string `http:"header=Link"`
	Todos []Todo `result:"*"`
}

func (s *Service) List(c *app.Ctx[gowuwu.NoInput]) (Page, gowuwu.NoErrors) {
	return Page{Link: "next", Todos: []Todo{{ID: 1, Title: "Milk"}}}, nil
}

func (s *Service) Get(c *app.Ctx[TodoID]) (Todo, gowuwu.Err[TodoNotFound]) {
	return find(c, c.In.ID)
}
