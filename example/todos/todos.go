// Package todos has normal functions. It doesn't know the app or the channels.
package todos

import (
	"context"
	"fmt"
	"strings"
	"sync"

	"example.com/todoapp/auth"
	"example.com/todoapp/money"
	"github.com/gowuwu/gowuwu"
)

type Todo struct {
	ID    int    `json:"id"`
	Title string `json:"title"`
	By    string `json:"by"`
}

type (
	TodoNotFound struct{ gowuwu.NotFound[TodoNotFound] }
	NoCredit     struct {
		gowuwu.Forbidden[NoCredit] `http:"status=402" message:"no credit left"`
	}
	NameTaken struct {
		gowuwu.Conflict[NameTaken] `code:"title_taken"`
		Name                       string `json:"name"`
	}
)

func (e NameTaken) Error() string { return fmt.Sprintf("%q is taken", e.Name) }

// Service keeps what is the same for every call. A real one has a DB.
type Service struct {
	mu    sync.Mutex
	todos []Todo
}

// ---- create

type NewTodo struct {
	Title string    `json:"title" validate:"required,max=100"`
	User  auth.User `ext:"auth"`
}

func (in *NewTodo) InTransform(context.Context) error {
	in.Title = strings.TrimSpace(in.Title)
	return nil
}

type Created struct {
	Status   int    `http:"status=201"`
	Location string `http:"header=Location"`
	Todo     `result:"*"`
}

func (s *Service) Create(_ context.Context, in NewTodo) (Created, gowuwu.Err2[NoCredit, NameTaken]) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if in.Title == "paid" {
		return Created{}, NoCredit{}
	}
	for _, t := range s.todos {
		if t.Title == in.Title {
			return Created{}, NameTaken{Name: in.Title}
		}
	}
	todo := Todo{len(s.todos) + 1, in.Title, in.User.Name}
	s.todos = append(s.todos, todo)
	return Created{Location: fmt.Sprintf("/v1/todos/%d", todo.ID), Todo: todo}, nil
}

// ---- get

type TodoID struct {
	ID int `json:"id" validate:"required"`
}

func (s *Service) Get(_ context.Context, in TodoID) (Todo, gowuwu.Err[TodoNotFound]) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if in.ID < 1 || in.ID > len(s.todos) {
		return Todo{}, fmt.Errorf("todo %d: %w", in.ID, TodoNotFound{})
	}
	return s.todos[in.ID-1], nil
}

// ---- list, with an optional login

type Search struct {
	Query string            `json:"query" http:"query=q"`
	Trace string            `json:"trace" http:"header=X-Trace" cli:"flag=trace-id"`
	User  auth.OptionalUser `ext:"auth"`
}

type Page struct {
	For   string `json:"for"`
	Trace string `json:"trace"`
	Todos []Todo `json:"todos"`
}

func (s *Service) List(_ context.Context, in Search) (Page, gowuwu.NoErrors) {
	s.mu.Lock()
	defer s.mu.Unlock()
	page := Page{For: "everybody", Trace: in.Trace, Todos: []Todo{}}
	if u, ok := in.User.User(); ok {
		page.For = u.Name
	}
	for _, t := range s.todos {
		if strings.Contains(t.Title, in.Query) {
			page.Todos = append(page.Todos, t)
		}
	}
	return page, nil
}

// ---- others

// DeleteAll doesn't need the user, so it is protected only if its chain says so.
func (s *Service) DeleteAll(context.Context, gowuwu.NoInput) (gowuwu.NoOutput, gowuwu.NoErrors) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.todos = nil
	return gowuwu.NoOutput{}, nil
}

type Payment struct {
	Amount money.Money `json:"amount" validate:"positive"`
	User   auth.User   `ext:"auth"`
}

type Receipt struct {
	By     string      `json:"by"`
	Amount money.Money `json:"amount"`
}

// Pay is a normal function, without a Service.
func Pay(_ context.Context, in Payment) (Receipt, gowuwu.NoErrors) {
	return Receipt{in.User.Name, in.Amount}, nil
}
