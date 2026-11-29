package todo

import (
	"net/http"
	"slices"
	"sync"

	"errtypes/gowuwu"
)

type Todo struct {
	ID    int    `json:"id"`
	Title string `json:"title"`
	Done  bool   `json:"done"`
}

var (
	ErrNotFound = gowuwu.NewError(http.StatusNotFound, "todo not found")
	ErrReserved = gowuwu.NewError(http.StatusBadRequest, "this title is reserved")
)

type TooMany struct {
	Max int `json:"max"`
}

func (TooMany) Error() string { return "too many todos" }
func (TooMany) Status() int   { return http.StatusTooManyRequests }

type Store struct {
	mu    sync.Mutex
	next  int
	limit int
	items map[int]Todo
}

func NewStore(limit int) *Store { return &Store{limit: limit, items: map[int]Todo{}} }

func (s *Store) List(done *bool) []Todo {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []Todo{}
	for _, t := range s.items {
		if done == nil || t.Done == *done {
			out = append(out, t)
		}
	}
	slices.SortFunc(out, func(a, b Todo) int { return a.ID - b.ID })
	return out
}

func (s *Store) Get(id int) (Todo, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	t, ok := s.items[id]
	if !ok {
		return Todo{}, ErrNotFound
	}
	return t, nil
}

func (s *Store) Insert(title string) (Todo, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.items) >= s.limit {
		return Todo{}, TooMany{Max: s.limit}
	}
	s.next++
	t := Todo{ID: s.next, Title: title}
	s.items[t.ID] = t
	return t, nil
}

func (s *Store) Update(id int, title string, done bool) (Todo, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.items[id]; !ok {
		return Todo{}, ErrNotFound
	}
	t := Todo{ID: id, Title: title, Done: done}
	s.items[id] = t
	return t, nil
}

func (s *Store) Delete(id int) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.items[id]; !ok {
		return ErrNotFound
	}
	delete(s.items, id)
	return nil
}
