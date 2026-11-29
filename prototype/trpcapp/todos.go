package main

import (
	"context"
	"strconv"
	"strings"
	"sync"
	"time"

	"example.com/auth"
	"github.com/gowuwu/gowuwu"
	"github.com/gowuwu/gowuwu/web"
)

var (
	ErrNotFound = gowuwu.NotFound("todo not found")
	ErrFull     = gowuwu.Conflict("buy more space").With(web.Status(402))
)

type Todo struct {
	ID    int
	Title string
	By    string
	Lang  string
	Due   *time.Time
}

func (t Todo) EventID() string { return strconv.Itoa(t.ID) }

type TodoID struct {
	ID int `validate:"required"`
}

type NewTodo struct {
	Title string `validate:"required,max=20"`
}

func (in *NewTodo) InTransform(context.Context) error {
	in.Title = strings.TrimSpace(in.Title)
	return nil
}

type Since struct {
	LastEventID string `json:"lastEventId"`
}

type Todos struct {
	mu   sync.Mutex
	list []Todo
	add  chan struct{} // closed and replaced when a todo is added
}

func newTodos() *Todos { return &Todos{add: make(chan struct{})} }

// after returns the todos after the ID, and a channel that is closed when there is another.
func (t *Todos) after(id int) ([]Todo, <-chan struct{}) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return append([]Todo{}, t.list[min(id, len(t.list)):]...), t.add
}

func (t *Todos) List(c *gowuwu.Ctx[gowuwu.NoInput]) ([]Todo, error) {
	all, _ := t.after(0)
	return all, nil
}

func (t *Todos) Get(c *gowuwu.Ctx[TodoID]) (Todo, error) {
	if all, _ := t.after(c.In.ID - 1); len(all) > 0 {
		return all[0], nil
	}
	return Todo{}, ErrNotFound
}

func (t *Todos) Create(c *Ctx[NewTodo]) (Todo, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(t.list) == 5 {
		return Todo{}, ErrFull
	}
	todo := Todo{ID: len(t.list) + 1, Title: c.In.Title, By: c.Ext().MustUser().Name, Lang: c.Ext().Lang()}
	t.list = append(t.list, todo)
	close(t.add)
	t.add = make(chan struct{})
	return todo, nil
}

func (t *Todos) Clear(c *gowuwu.Ctx[gowuwu.NoInput]) (gowuwu.NoOutput, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.list = nil
	return nil, nil
}

// Watch sends every todo after the last one that the client saw, then each new one.
func (t *Todos) Watch(c *Ctx[Since]) (gowuwu.Stream[Todo], error) {
	_ = auth.MustUser(c)
	last, _ := strconv.Atoi(c.In.LastEventID)
	return func(yield func(Todo, error) bool) {
		for {
			todos, more := t.after(last)
			for _, todo := range todos {
				if last = todo.ID; !yield(todo, nil) {
					return
				}
			}
			select {
			case <-c.Done():
				return
			case <-more:
			}
		}
	}, nil
}
