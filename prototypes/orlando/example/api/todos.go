package api

import (
	"context"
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

type Todo struct {
	ID    int
	Title string
	By    string
}

type TodoID struct {
	ID int `validate:"required"`
}

type NewTodo struct {
	Title string `validate:"required,max=100"`
}

func (in *NewTodo) InTransform(context.Context) error {
	in.Title = strings.TrimSpace(in.Title)
	return nil
}

type EditTodo struct {
	TodoID
	Title string `validate:"required,max=100"`
}

type DeleteTodo struct {
	ID int `validate:"required,max=100"`
}

func (in *DeleteTodo) CLI(a *cli.Args) error {
	a.Confirm("Delete todo %d?", in.ID)
	return nil
}

type Created struct {
	Status   int    `status:"201"`
	Location string `header:"Location"`
	Todo
}

type Saved struct {
	Status int `status:"200,201"`
	Todo
}

type Page struct {
	Link  string `header:"Link"`
	Todos []Todo `body:"*"`
}

type CSV struct {
	Type string `header:"Content-Type" default:"text/csv"`
	Data []byte `body:"*"`
}

type LoggedOut struct {
	Session http.Cookie `header:"Set-Cookie"`
}

type (
	TodoNotFound    struct{ gowuwu.NotFound[TodoNotFound] }
	AlreadyArchived struct {
		gowuwu.Conflict[AlreadyArchived]
	}
	TodoLocked    struct{ gowuwu.Conflict[TodoLocked] }
	TitleReserved struct{ gowuwu.Invalid[TitleReserved] }
)

type NoCredit struct {
	gowuwu.Fail[NoCredit] `status:"402" message:"no credit left"`
}

type TooManyTodos struct {
	gowuwu.Limited[TooManyTodos]
	RetryAfter int `header:"Retry-After"`
	Max        int
}
