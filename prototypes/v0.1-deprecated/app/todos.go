package main

import (
	"context"
	"strings"

	"example.com/auth"
	"github.com/gowuwu/gowuwu"
)

type Todo struct {
	ID    int
	Title string
	By    string
	Lang  string
	Done  bool
}

type ListTodos struct{ Done *bool }

type TodoID struct {
	ID int `validate:"required"`
}

type EditTodo struct {
	ID    int    `validate:"required"`
	Title string `validate:"required,max=100"`
	Done  bool
}

type NewTodo struct {
	Title string `validate:"required,max=100"`
}

func (in *NewTodo) InTransform(ctx context.Context) error {
	in.Title = strings.TrimSpace(in.Title)
	return nil
}

var (
	ErrNotFound = gowuwu.NotFound("todo not found")
	ErrReserved = gowuwu.Invalid("this title is reserved")
)

type Todos struct{ db *DB }

func (t *Todos) List(c *Ctx[ListTodos]) ([]Todo, error) { return t.db.List(c, c.In.Done) }
func (t *Todos) Get(c *Ctx[TodoID]) (Todo, error)       { return t.db.Get(c, c.In.ID) }

func (t *Todos) Create(c *Ctx[NewTodo]) (Todo, error) {
	return t.add(c, c.In.Title, c.Ext().MustUser(), c.Ext().Lang())
}

type TitleList struct {
	Titles []string `validate:"required"`
}

func (t *Todos) Import(c *Ctx[TitleList]) (int, error) {
	user, lang := c.Ext().MustUser(), c.Ext().Lang()
	for n, title := range c.In.Titles {
		if _, err := t.add(c, title, user, lang); err != nil {
			return n, err
		}
	}
	return len(c.In.Titles), nil
}

// add is an ordinary function. Create and Import share it.
func (t *Todos) add(ctx context.Context, title string, by auth.User, lang string) (Todo, error) {
	if title = strings.TrimSpace(title); title == "inbox" {
		return Todo{}, ErrReserved
	}
	return t.db.Insert(ctx, Todo{Title: title, By: by.Name, Lang: lang})
}

func (t *Todos) Update(c *Ctx[EditTodo]) (Todo, error) {
	return t.db.Update(c, c.In.ID, c.In.Title, c.In.Done)
}

func (t *Todos) Delete(c *Ctx[TodoID]) (gowuwu.NoOutput, error) {
	return nil, t.db.Delete(c, c.In.ID)
}

func (t *Todos) Export(c *Ctx[gowuwu.NoInput]) (gowuwu.Stream[Todo], error) {
	return t.db.All(c)
}

func (t *Todos) Cleanup(c *Ctx[gowuwu.NoInput]) (gowuwu.NoOutput, error) {
	return nil, t.db.DeleteDone(c)
}
