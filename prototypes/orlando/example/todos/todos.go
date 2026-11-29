// Package todos has everything about todos. Each command is next to its input, output and
// errors.
package todos

import (
	"context"
	"fmt"
	"net/http"
	"strings"

	"example.com/todoapp/app"
	"github.com/gowuwu/gowuwu"
	"github.com/gowuwu/gowuwu/cli"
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

// ---- used by more than one command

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

// ---- list

type Page struct {
	Link  string `header:"Link"`
	Todos []Todo `body:"*"`
}

func (s *Service) List(c *app.Ctx[gowuwu.NoInput]) (Page, gowuwu.NoErrors) {
	return Page{Link: "next", Todos: []Todo{{ID: 1, Title: "Milk"}}}, nil
}

// ---- create

type NewTodo struct {
	Title string `validate:"required,max=100"`
}

func (in *NewTodo) InTransform(context.Context) error {
	in.Title = strings.TrimSpace(in.Title)
	return nil
}

type Created struct {
	Status   int    `status:"201"`
	Location string `header:"Location"`
	Todo
}

type TitleReserved struct{ gowuwu.Invalid[TitleReserved] }

type NoCredit struct {
	gowuwu.Fail[NoCredit] `status:"402" message:"no credit left"`
}

type TooManyTodos struct {
	gowuwu.Limited[TooManyTodos]
	RetryAfter int `header:"Retry-After"`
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

// ---- get

func (s *Service) Get(c *app.Ctx[TodoID]) (Todo, gowuwu.Err[TodoNotFound]) {
	return find(c, c.In.ID)
}

// ---- put

type EditTodo struct {
	TodoID
	Title string `validate:"required,max=100"`
}

type Saved struct {
	Status int `status:"200,201"`
	Todo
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

// ---- archive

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

// ---- delete

type DeleteTodo struct {
	ID int `validate:"required,max=100"`
}

func (in *DeleteTodo) CLI(a *cli.Args) error {
	a.Confirm("Delete todo %d?", in.ID)
	return nil
}

func (s *Service) Delete(c *app.Ctx[DeleteTodo]) (gowuwu.NoOutput, gowuwu.Err[TodoNotFound]) {
	s.Deleted = append(s.Deleted, c.In.ID)
	return nil, nil
}

// ---- export

type CSV struct {
	Type string `header:"Content-Type" default:"text/csv"`
	Data []byte `body:"*"`
}

func (s *Service) Export(c *app.Ctx[gowuwu.NoInput]) (CSV, gowuwu.NoErrors) {
	return CSV{Data: []byte("1,Milk\n")}, nil
}

// ---- logout

type LoggedOut struct {
	Session http.Cookie `header:"Set-Cookie"`
}

func (s *Service) Logout(c *app.Ctx[gowuwu.NoInput]) (LoggedOut, gowuwu.NoErrors) {
	return LoggedOut{Session: http.Cookie{Name: "session", Value: "SECRET", MaxAge: -1}}, nil
}

// ---- sweep

func (s *Service) Sweep(c *app.Ctx[gowuwu.NoInput]) (int, gowuwu.NoErrors) {
	return 0, NoCredit{} // not declared
}
