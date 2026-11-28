package main

import (
	"context"
	"time"

	"github.com/gowuwu/gowuwu/app"
	"github.com/gowuwu/gowuwu/opt"
	"github.com/gowuwu/gowuwu/problem"
)

type Todos struct{ db *DB }

func NewTodos(db *DB) *Todos { return &Todos{db: db} }

type ListTodos struct {
	User   User
	Status Status `query:"status" validate:"omitempty,oneof=open done"`
	Limit  int    `query:"limit" default:"20" validate:"min=1,max=100"`
	After  string `query:"after"`
}

func (t *Todos) List(c *app.Ctx[ListTodos]) ([]Todo, error) {
	in := c.Input
	return t.db.List(c, in.User.Org, Filter{Status: in.Status, Limit: in.Limit, After: in.After})
}

type GetTodo struct {
	User User
	ID   string `path:"id"`
}

func (t *Todos) Get(c *app.Ctx[GetTodo]) (Todo, error) {
	return t.find(c, c.Input.User, c.Input.ID)
}

type CreateTodo struct {
	User  User
	Org   Org
	Title string     `json:"title" validate:"required,max=200"`
	Due   *time.Time `json:"due"`
}

func (in CreateTodo) Validate() error {
	if in.Title == "inbox" {
		return problem.Invalid("title", `"inbox" is reserved`)
	}
	if in.Due != nil && in.Due.Before(time.Now()) {
		return problem.Invalid("due", "must be in the future")
	}
	return nil
}

func (t *Todos) Create(c *app.Ctx[CreateTodo]) (Todo, error) {
	return t.create(c, c.Input.User, c.Input.Org, c.Input.Title, c.Input.Due)
}

type QuickAdd struct {
	User  User
	Org   Org
	Title string `form:"title" validate:"required,max=200"`
	Due   string `form:"due" validate:"omitempty,datetime=2006-01-02"`
	TZ    string `cookie:"tz" default:"UTC" validate:"timezone"`
}

func (t *Todos) QuickAdd(c *app.Ctx[QuickAdd]) (Todo, error) {
	in := c.Input
	var due *time.Time
	if in.Due != "" {
		loc, _ := time.LoadLocation(in.TZ)
		d, _ := time.ParseInLocation("2006-01-02", in.Due, loc)
		due = &d
	}
	return t.create(c, in.User, in.Org, in.Title, due)
}

type UpdateTodo struct {
	User User
	ID   string `path:"id"`

	Title  *string `json:"title" validate:"omitempty,max=200"`
	Status *Status `json:"status" validate:"omitempty,oneof=open done"`

	Note opt.Nullable[string] `json:"note" validate:"omitempty,max=2000"`
}

func (t *Todos) Update(c *app.Ctx[UpdateTodo]) (Todo, error) {
	in := c.Input
	todo, err := t.find(c, in.User, in.ID)
	if err != nil {
		return Todo{}, err
	}
	if err := canUpdate.Check(in.User, todo); err != nil {
		return Todo{}, err
	}
	if in.Title != nil {
		todo.Title = *in.Title
	}
	if in.Status != nil && *in.Status != todo.Status {
		todo.Status = *in.Status
		todo.Closed = nil
		if todo.Status == StatusDone {
			now := time.Now().UTC()
			todo.Closed = &now
		}
	}
	switch {
	case in.Note.IsNull():
		todo.Note = ""
	case in.Note.IsSet():
		todo.Note = in.Note.Value()
	}
	return todo, t.db.Save(c, todo)
}

type DeleteTodo struct {
	User User
	ID   string `path:"id"`
}

func (t *Todos) Delete(c *app.Ctx[DeleteTodo]) error {
	todo, err := t.find(c, c.Input.User, c.Input.ID)
	if err != nil {
		return err
	}
	if err := canDelete.Check(c.Input.User, todo); err != nil {
		return err
	}
	t.db.Delete(c, todo.Org, todo.ID)
	c.Log().Info("todo deleted", "id", todo.ID, "by", c.Input.User.ID)
	return nil
}

func (t *Todos) find(ctx context.Context, u User, id string) (Todo, error) {
	todo, ok := t.db.Find(ctx, u.Org, id)
	if !ok {
		return Todo{}, ErrNotFound.Detail("no todo with id %q", id)
	}
	return todo, nil
}

func (t *Todos) create(ctx context.Context, u User, o Org, title string, due *time.Time) (Todo, error) {
	if max := o.Plan.MaxTodos(); t.db.Count(ctx, o.ID) >= max {
		return Todo{}, ErrTooMany.With(Quota{Max: max})
	}
	return t.db.Insert(ctx, Todo{Org: o.ID, Owner: u.ID, Title: title, Due: due, Status: StatusOpen})
}
