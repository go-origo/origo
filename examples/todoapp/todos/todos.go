// Package todos implements todo domain commands without importing any transport channel.
package todos

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/gowuwu/gowuwu"
	"github.com/gowuwu/gowuwu/examples/todoapp/auth"
	"github.com/gowuwu/gowuwu/examples/todoapp/money"
)

// Todo represents a todo item.
type Todo struct {
	ID    int    `json:"id"`
	Title string `json:"title"`
	By    string `json:"by"`
}

type (
	// TodoNotFound indicates the requested todo does not exist.
	TodoNotFound struct{ gowuwu.NotFound[TodoNotFound] }
	// NoCredit demonstrates an overridden 402 HTTP status on a Forbidden error.
	NoCredit struct {
		gowuwu.Forbidden[NoCredit] `http:"status=402" message:"no credit left"`
	}
	// NameTaken demonstrates a custom code, Error() message, and payload field.
	NameTaken struct {
		gowuwu.Conflict[NameTaken] `code:"title_taken"`
		Name                       string `json:"name"`
	}
)

// Error returns a formatted message containing the taken title.
func (e NameTaken) Error() string { return fmt.Sprintf("%q is taken", e.Name) }

// Service holds application-scoped todo state.
type Service struct {
	mu    sync.Mutex
	todos []Todo
}

// NewTodo is the input for creating a todo.
type NewTodo struct {
	Title string    `json:"title" validate:"required,max=100"`
	User  auth.User `ext:"auth"`
}

// InTransform trims leading and trailing whitespace from Title.
func (in *NewTodo) InTransform(context.Context) error {
	in.Title = strings.TrimSpace(in.Title)
	return nil
}

// Created is the response returned after creating a todo.
type Created struct {
	Status   int    `http:"status=201"`
	Location string `http:"header=Location"`
	Todo     `result:"*"`
}

// Create inserts a new todo for the authenticated user.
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
	todo := Todo{ID: len(s.todos) + 1, Title: in.Title, By: in.User.Name}
	s.todos = append(s.todos, todo)
	return Created{Location: fmt.Sprintf("/v1/todos/%d", todo.ID), Todo: todo}, nil
}

// TodoID identifies a todo by numeric ID.
type TodoID struct {
	ID int `json:"id" validate:"required,min=1"`
}

// Get fetches a single todo by ID.
func (s *Service) Get(_ context.Context, in TodoID) (Todo, gowuwu.Err[TodoNotFound]) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if in.ID < 1 || in.ID > len(s.todos) {
		return Todo{}, fmt.Errorf("todo %d: %w", in.ID, TodoNotFound{})
	}
	return s.todos[in.ID-1], nil
}

// Search queries todos with optional authentication and an outside trace header/flag.
type Search struct {
	Query string            `json:"query" http:"query=q"`
	Trace string            `json:"trace" http:"header=X-Trace" cli:"flag=trace-id"`
	User  auth.OptionalUser `ext:"auth"`
}

// Page holds filtered todos along with caller metadata.
type Page struct {
	For   string `json:"for"`
	Trace string `json:"trace"`
	Todos []Todo `json:"todos"`
}

// List returns matching todos for anonymous or authenticated callers.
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

// DeleteAll clears all todos.
func (s *Service) DeleteAll(context.Context, gowuwu.NoInput) (gowuwu.NoOutput, gowuwu.NoErrors) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.todos = nil
	return gowuwu.NoOutput{}, nil
}

// Payment is the input for Pay.
type Payment struct {
	Amount money.Money `json:"amount" validate:"positive"`
	User   auth.User   `ext:"auth"`
}

// Receipt is returned by Pay.
type Receipt struct {
	By     string      `json:"by"`
	Amount money.Money `json:"amount"`
}

// Pay processes a payment using the custom Money type and positive rule.
func Pay(_ context.Context, in Payment) (Receipt, gowuwu.NoErrors) {
	return Receipt{By: in.User.Name, Amount: in.Amount}, nil
}

// CSVExport returns todos formatted as CSV on HTTP and raw text on CLI/MCP.
type CSVExport struct {
	ContentType string `http:"header=Content-Type" default:"text/csv"`
	Body        string `result:"*"`
}

// Export renders all todos as CSV.
func (s *Service) Export(context.Context, gowuwu.NoInput) (CSVExport, gowuwu.NoErrors) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var b strings.Builder
	b.WriteString("id,title,by\n")
	for _, t := range s.todos {
		fmt.Fprintf(&b, "%d,%s,%s\n", t.ID, t.Title, t.By)
	}
	return CSVExport{Body: b.String()}, nil
}

// WindowInput demonstrates time.Duration validation and cross-field Validate.
type WindowInput struct {
	Start time.Duration `json:"start" validate:"min=1s"`
	End   time.Duration `json:"end" validate:"min=1s"`
	User  auth.User     `ext:"auth"`
}

// Validate enforces that End is strictly after Start.
func (in *WindowInput) Validate(context.Context) error {
	if in.End <= in.Start {
		return gowuwu.ValidationErrors(gowuwu.FieldError{Field: "end", Message: "must be after start"})
	}
	return nil
}

// WindowOut reports the scheduled duration span.
type WindowOut struct {
	Span time.Duration `json:"span"`
	By   string        `json:"by"`
}

// ScheduleWindow returns the duration span between Start and End.
func ScheduleWindow(_ context.Context, in WindowInput) (WindowOut, gowuwu.NoErrors) {
	return WindowOut{Span: in.End - in.Start, By: in.User.Name}, nil
}

// SessionOut demonstrates setting an HTTP cookie from a command output.
type SessionOut struct {
	Cookie *http.Cookie `http:"header=Set-Cookie"`
	User   string       `result:"*"`
}

// IssueSession issues a session cookie for the signed-in user.
func IssueSession(_ context.Context, in struct {
	User auth.User `ext:"auth"`
}) (SessionOut, gowuwu.NoErrors) {
	return SessionOut{
		Cookie: &http.Cookie{Name: "todo_sid", Value: "sid:" + in.User.Name, Path: "/", HttpOnly: true},
		User:   in.User.Name,
	}, nil
}

// ReadSession reads a session cookie sent by the HTTP client.
func ReadSession(_ context.Context, in struct {
	Session string `http:"cookie=todo_sid" validate:"required"`
}) (string, gowuwu.NoErrors) {
	return in.Session, nil
}
