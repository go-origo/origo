package main

import (
	"context"
	"time"
	"unicode/utf8"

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
	if err := validateTitle(in.Title); err != nil {
		return err
	}
	return validateDue(in.Due)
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

func (in QuickAdd) Validate() error {
	if err := validateTitle(in.Title); err != nil {
		return err
	}
	if in.Due == "" {
		return nil
	}
	due, err := parseDueDate(in.Due, in.TZ)
	if err != nil {
		return err
	}
	return validateDue(due)
}

func (t *Todos) QuickAdd(c *app.Ctx[QuickAdd]) (app.Response[Todo], error) {
	in := c.Input
	var due *time.Time
	if in.Due != "" {
		d, err := parseDueDate(in.Due, in.TZ)
		if err != nil {
			return app.Response[Todo]{}, err
		}
		due = d
	}
	todo, err := t.create(c, in.User, in.Org, in.Title, due)
	if err != nil {
		return app.Response[Todo]{}, err
	}
	return app.SeeOther("/todos/"+todo.ID, todo), nil
}

type UpdateTodo struct {
	User User
	ID   string `path:"id"`

	Title  *string `json:"title" validate:"omitnil,min=1,max=200"`
	Status *Status `json:"status" validate:"omitnil,oneof=open done"`

	Note opt.Nullable[string] `json:"note" validate:"omitempty,max=2000"`
}

func (in UpdateTodo) Validate() error {
	if in.Title != nil {
		return validateTitle(*in.Title)
	}
	return nil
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
	if err := t.db.Delete(c, todo.Org, todo.ID); err != nil {
		return err
	}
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
	max := o.Plan.MaxTodos()
	todo, ok, err := t.db.InsertIfUnderLimit(ctx, max, Todo{
		Org:    o.ID,
		Owner:  u.ID,
		Title:  title,
		Due:    due,
		Status: StatusOpen,
	})
	if err != nil {
		return Todo{}, err
	}
	if !ok {
		return Todo{}, ErrTooMany.With(Quota{Max: max})
	}
	return todo, nil
}

func validateTitle(title string) error {
	if n := utf8.RuneCountInString(title); n == 0 || n > 200 {
		return problem.Invalid("title", "must be 1-200 characters")
	}
	if title == "inbox" {
		return problem.Invalid("title", `"inbox" is reserved`)
	}
	return nil
}

func validateDue(due *time.Time) error {
	if due != nil && due.Before(time.Now()) {
		return problem.Invalid("due", "must be in the future")
	}
	return nil
}

func parseDueDate(raw, tz string) (*time.Time, error) {
	loc, err := time.LoadLocation(tz)
	if err != nil {
		return nil, problem.Invalid("tz", "unknown timezone")
	}
	d, err := time.ParseInLocation("2006-01-02", raw, loc)
	if err != nil {
		return nil, problem.Invalid("due", "must be YYYY-MM-DD")
	}
	endOfDay := d.AddDate(0, 0, 1).Add(-time.Second)
	return &endOfDay, nil
}
