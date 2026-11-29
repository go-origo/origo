package main

import (
	"cmp"
	"context"
	"iter"
	"maps"
	"slices"
	"sync"

	"example.com/todoapp/auth"
)

type DB struct {
	mu   sync.Mutex
	last int
	m    map[int]Todo
}

func OpenDB() *DB { return &DB{last: 1, m: map[int]Todo{1: {ID: 1, Title: "Buy milk"}}} }

func (d *DB) List(_ context.Context, done *bool) ([]Todo, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	l := slices.SortedFunc(maps.Values(d.m), func(a, b Todo) int { return cmp.Compare(a.ID, b.ID) })
	return slices.DeleteFunc(l, func(t Todo) bool { return done != nil && t.Done != *done }), nil
}
func (d *DB) Get(_ context.Context, id int) (Todo, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if t, ok := d.m[id]; ok {
		return t, nil
	}
	return Todo{}, ErrNotFound
}
func (d *DB) Insert(_ context.Context, t Todo) (Todo, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.last++
	t.ID = d.last
	d.m[t.ID] = t
	return t, nil
}

// FindUser accepts "ada" and "bob". It's only an example: check real tokens.
func (d *DB) FindUser(_ context.Context, token string) (auth.User, error) {
	if token == "ada" || token == "bob" {
		return auth.User{Name: token}, nil
	}
	return auth.User{}, auth.ErrSignIn
}

func (d *DB) Update(c context.Context, id int, title string, done bool) (Todo, error) {
	t, err := d.Get(c, id)
	if err != nil {
		return t, err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	t.Title, t.Done = title, done
	d.m[id] = t
	return t, nil
}
func (d *DB) Delete(c context.Context, id int) error {
	if _, err := d.Get(c, id); err != nil {
		return err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.m, id)
	return nil
}
func (d *DB) DeleteDone(context.Context) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	maps.DeleteFunc(d.m, func(_ int, t Todo) bool { return t.Done })
	return nil
}
func (d *DB) All(c context.Context) (iter.Seq2[Todo, error], error) {
	l, err := d.List(c, nil)
	return func(yield func(Todo, error) bool) {
		for _, t := range l {
			if !yield(t, nil) {
				return
			}
		}
	}, err
}
