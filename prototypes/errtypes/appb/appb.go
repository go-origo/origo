package appb

import (
	"errtypes/gowuwu"
	"errtypes/todo"
)

type TodoID struct {
	ID int `json:"id"`
}

type ListTodos struct {
	Done *bool `json:"done"`
}

type NewTodo struct {
	Title string `json:"title" validate:"required,max=100"`
}

type EditTodo struct {
	TodoID
	Title string `json:"title" validate:"required,max=100"`
	Done  bool   `json:"done"`
}

var (
	_ = gowuwu.Errors[TodoID](todo.ErrNotFound)
	_ = gowuwu.Errors[NewTodo](todo.ErrReserved, todo.TooMany{})
	_ = gowuwu.Errors[EditTodo](todo.ErrReserved)
)

type Todos struct{ store *todo.Store }

func (t *Todos) List(c *gowuwu.Ctx[ListTodos]) ([]todo.Todo, error) {
	return t.store.List(c.In.Done), nil
}

func (t *Todos) Get(c *gowuwu.Ctx[TodoID]) (todo.Todo, error) {
	return t.store.Get(c.In.ID)
}

func (t *Todos) Create(c *gowuwu.Ctx[NewTodo]) (todo.Todo, error) {
	if c.In.Title == "inbox" {
		return todo.Todo{}, todo.ErrReserved
	}
	return t.store.Insert(c.In.Title)
}

func (t *Todos) Update(c *gowuwu.Ctx[EditTodo]) (todo.Todo, error) {
	if c.In.Title == "inbox" {
		return todo.Todo{}, todo.ErrReserved
	}
	return t.store.Update(c.In.ID, c.In.Title, c.In.Done)
}

func (t *Todos) Delete(c *gowuwu.Ctx[TodoID]) (gowuwu.NoOutput, error) {
	return nil, t.store.Delete(c.In.ID)
}

func New(limit int) *gowuwu.App {
	todos := &Todos{store: todo.NewStore(limit)}
	app := gowuwu.New("todo", "1.0.0")
	app.Get("/todos", todos.List)
	app.Post("/todos", todos.Create).Status(201)
	app.Get("/todos/{id}", todos.Get)
	app.Put("/todos/{id}", todos.Update)
	app.Delete("/todos/{id}", todos.Delete)
	return app
}
