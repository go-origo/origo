// Package todos has everything about todos. This file has the interface, what more than one
// command uses, and the smallest commands. Each other command has its own file.
package todos

import (
	"fmt"
	"slices"
	"strings"

	"example.com/playground/app"
	"example.com/playground/store"
	"github.com/gowuwu/gowuwu"
)

type TodoCommands interface {
	List(c *app.Ctx[Search]) (Page, gowuwu.NoErrors)
	Get(c *app.Ctx[TodoID]) (Todo, gowuwu.Err[TodoNotFound])
	Create(c *app.Ctx[NewTodo]) (Created, gowuwu.Err3[TitleReserved, NoCredit, TooManyTodos])
	Put(c *app.Ctx[EditTodo]) (Saved, gowuwu.NoErrors)
	Archive(c *app.Ctx[TodoID]) (Todo, gowuwu.Err2[TodoNotFound, AlreadyArchived])
	Delete(c *app.Ctx[DeleteTodo]) (gowuwu.NoOutput, gowuwu.Err[TodoNotFound])
	Export(c *app.Ctx[gowuwu.NoInput]) (CSV, gowuwu.NoErrors)
	Sweep(c *app.Ctx[gowuwu.NoInput]) (Swept, gowuwu.NoErrors)
}

// Service has the dependencies of the commands in its fields.
type Service struct{ db *store.Store }

// New returns the interface: if a method is missing or a signature is wrong, it doesn't compile.
func New(db *store.Store) TodoCommands { return &Service{db} }

type Todo = store.Todo

type TodoID struct {
	ID int `validate:"required"` // on HTTP it comes from {id}, on the CLI it is --id or the first value
}

type TodoNotFound struct{ gowuwu.NotFound[TodoNotFound] } // 404 todo_not_found "todo not found"

func (s *Service) Get(c *app.Ctx[TodoID]) (t Todo, err gowuwu.Err[TodoNotFound]) {
	found := false
	if err := s.db.View(func(all []Todo) {
		if i := store.Index(all, c.In.ID); i >= 0 {
			t, found = all[i], true
		}
	}); err != nil {
		return t, err
	}
	if !found {
		return t, fmt.Errorf("store: %w", TodoNotFound{}) // errors.Is still sees it
	}
	return t, nil
}

// Search shows the http tag: a channel reads only its own tag, the others see a plain value.
type Search struct {
	Q        string `http:"query=q"` // ?q=milk, --q milk, a tool argument
	Page     int    `http:"query=page" validate:"max=1000"`
	Archived bool   `http:"query"`
	Trace    string `http:"header=X-Trace" cli:"flag=trace"`
}

const pageSize = 5

// Page has a header and a result, so every field needs a tag.
type Page struct {
	Link  string `http:"header=Link"`
	Todos []Todo `result:"*"`
}

func (s *Service) List(c *app.Ctx[Search]) (Page, gowuwu.NoErrors) {
	var found []Todo
	err := s.db.View(func(all []Todo) {
		for _, t := range all {
			if t.Archived == c.In.Archived && strings.Contains(strings.ToLower(t.Title), strings.ToLower(c.In.Q)) {
				found = append(found, t)
			}
		}
	})
	page := max(c.In.Page, 1)
	out := Page{Todos: []Todo{}}
	if from := (page - 1) * pageSize; from < len(found) {
		out.Todos = slices.Clone(found[from:min(from+pageSize, len(found))])
		if from+pageSize < len(found) {
			out.Link = fmt.Sprintf(`</todos?page=%d>; rel="next"`, page+1)
		}
	}
	return out, err
}
