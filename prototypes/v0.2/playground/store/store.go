// Package store keeps the todos in a JSON file, so the server and the CLI see the same data.
package store

import (
	"encoding/json"
	"errors"
	"os"
	"slices"
	"sync"
)

// ponytail: one mutex and a whole-file rewrite per change. Fine for a playground; a real app
// uses a database, and two processes writing at once can lose a change.
type Store struct {
	Path string
	mu   sync.Mutex
}

type Todo struct {
	ID       int
	Title    string
	By       string
	Team     string
	Archived bool
}

type data struct {
	Next  int
	Todos []Todo
}

// Open creates the file if it is missing. The app calls it from Init.
func (s *Store) Open() error {
	if _, err := os.Stat(s.Path); errors.Is(err, os.ErrNotExist) {
		return s.save(data{Next: 1})
	}
	_, err := s.load()
	return err
}

func (s *Store) load() (data, error) {
	b, err := os.ReadFile(s.Path)
	if err != nil {
		return data{}, err
	}
	var d data
	return d, json.Unmarshal(b, &d)
}

func (s *Store) save(d data) error {
	for _, t := range d.Todos { // a todo created with its own ID, by Put, keeps it free
		d.Next = max(d.Next, t.ID+1)
	}
	b, err := json.MarshalIndent(d, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(s.Path, b, 0o600)
}

// View reads the todos.
func (s *Store) View(f func([]Todo)) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	d, err := s.load()
	if err == nil {
		f(d.Todos)
	}
	return err
}

// Change can edit the todos and add new ones with next(). The file is saved if f returns nil.
func (s *Store) Change(f func(todos *[]Todo, next func() int) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	d, err := s.load()
	if err != nil {
		return err
	}
	next := func() int { d.Next++; return d.Next - 1 }
	if err := f(&d.Todos, next); err != nil {
		return err
	}
	return s.save(d)
}

// Index is the position of a todo, or -1.
func Index(todos []Todo, id int) int {
	return slices.IndexFunc(todos, func(t Todo) bool { return t.ID == id })
}
