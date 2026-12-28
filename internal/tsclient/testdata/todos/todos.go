// Package todos is a small app for the tests of the TypeScript client.
package todos

import (
	"context"
	"time"

	"github.com/go-origo/origo/core"
)

// Todo is one item of the list.
type Todo struct {
	ID     int        `json:"id"`
	Title  string     `json:"title"`
	DoneAt *time.Time `json:"done_at"`
}

// ListFull says that the list holds no more items.
type ListFull struct {
	core.Conflict[ListFull]
	Limit int `json:"limit"`
}

// NotFound says that no item has the ID.
type NotFound struct{ core.NotFound[NotFound] }

// Service holds the list.
type Service struct{}

// NewTodo is the input of Create.
type NewTodo struct {
	Title string `json:"title" validate:"required,max=100"`
}

// Create fails for the title "one too many".
func (Service) Create(_ context.Context, in NewTodo) (Todo, core.Err[ListFull]) {
	if in.Title == "one too many" {
		return Todo{}, ListFull{Limit: 10}
	}
	return Todo{ID: 1, Title: in.Title}, nil
}

// Search is the input of List.
type Search struct {
	Query string   `json:"query" http:"query=q"`
	Tags  []string `json:"tags"`
	Sort  string   `json:"sort" validate:"omitempty,oneof=title id"`
}

// List returns one item with the query and tags as its title.
func (Service) List(_ context.Context, in Search) ([]Todo, core.NoErrors) {
	title := in.Query
	for _, tag := range in.Tags {
		title += "+" + tag
	}
	return []Todo{{ID: 1, Title: title}}, nil
}

// ID names an item.
type ID struct {
	ID int `json:"id"`
}

// Delete knows only the item 1.
func (Service) Delete(_ context.Context, in ID) (core.NoOutput, core.Err[NotFound]) {
	if in.ID != 1 {
		return core.NoOutput{}, NotFound{}
	}
	return core.NoOutput{}, nil
}

// Routes registers the commands.
func Routes(a *core.App) {
	var s Service
	a.HTTP("POST /todos").Doc(core.Doc{Summary: "Create a todo"}).Command(s.Create)
	a.HTTP("GET /todos").Command(s.List)
	a.HTTP("DELETE /todos/{id}").Doc(core.Doc{Summary: "Delete a todo", Description: "It is gone for good."}).Command(s.Delete)
}
