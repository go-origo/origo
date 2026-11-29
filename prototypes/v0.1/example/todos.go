package main

import (
	"context"
	"strings"

	"example.com/todoapp/auth"
	"github.com/gowuwu/gowuwu"
)

type Todo struct {
	ID    int
	Title string
	By    string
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

type TitleList struct {
	Titles []string `validate:"required"`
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
	return t.add(c, c.In.Title, c.Ext().MustUser())
}

func (t *Todos) Import(c *Ctx[TitleList]) (int, error) {
	user := c.Ext().MustUser()
	for n, title := range c.In.Titles {
		if _, err := t.add(c, title, user); err != nil {
			return n, err
		}
	}
	return len(c.In.Titles), nil
}

// add è una normale funzione, usata da Create e Import.
func (t *Todos) add(ctx context.Context, title string, by auth.User) (Todo, error) {
	if title == "inbox" {
		return Todo{}, ErrReserved
	}
	return t.db.Insert(ctx, Todo{Title: title, By: by.Name})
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
