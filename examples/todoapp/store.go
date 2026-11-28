package main

import (
	"context"
	"fmt"
	"iter"
	"slices"
	"strings"
	"sync"
	"time"
)

type DB struct {
	mu    sync.Mutex
	next  int
	todos map[string]Todo
	orgs  map[string]Org
}

func OpenDB() *DB {
	return &DB{
		todos: map[string]Todo{},
		orgs: map[string]Org{
			"acme": {ID: "acme", Plan: PlanPro},
			"tiny": {ID: "tiny", Plan: PlanFree},
			"gone": {ID: "gone", Plan: PlanFree, Suspended: true},
		},
	}
}

func (db *DB) Ping(ctx context.Context) error { return nil }

func (db *DB) Org(ctx context.Context, id string) (Org, bool) {
	db.mu.Lock()
	defer db.mu.Unlock()
	o, ok := db.orgs[id]
	return o, ok
}

type Filter struct {
	Status Status
	Limit  int
	After  string
}

func (db *DB) List(ctx context.Context, org string, f Filter) ([]Todo, error) {
	out := []Todo{}
	for _, t := range db.sorted(org) {
		if t.ID <= f.After || (f.Status != "" && t.Status != f.Status) {
			continue
		}
		out = append(out, t)
		if len(out) == f.Limit {
			break
		}
	}
	return out, nil
}

func (db *DB) Find(ctx context.Context, org, id string) (Todo, bool) {
	db.mu.Lock()
	defer db.mu.Unlock()
	t, ok := db.todos[id]
	return t, ok && t.Org == org
}

func (db *DB) Count(ctx context.Context, org string) int {
	return len(db.sorted(org))
}

func (db *DB) Insert(ctx context.Context, t Todo) (Todo, error) {
	db.mu.Lock()
	defer db.mu.Unlock()
	db.next++
	t.ID = fmt.Sprintf("t%06d", db.next)
	t.Created = time.Now().UTC()
	db.todos[t.ID] = t
	return t, nil
}

func (db *DB) Save(ctx context.Context, t Todo) error {
	db.mu.Lock()
	defer db.mu.Unlock()
	db.todos[t.ID] = t
	return nil
}

func (db *DB) Delete(ctx context.Context, org, id string) {
	db.mu.Lock()
	defer db.mu.Unlock()
	if t, ok := db.todos[id]; ok && t.Org == org {
		delete(db.todos, id)
	}
}

func (db *DB) All(ctx context.Context, org string) iter.Seq2[Todo, error] {
	rows := db.sorted(org)
	return func(yield func(Todo, error) bool) {
		for _, t := range rows {
			if err := ctx.Err(); err != nil {
				yield(Todo{}, err)
				return
			}
			if !yield(t, nil) {
				return
			}
		}
	}
}

func (db *DB) Overdue(ctx context.Context, now time.Time) []Todo {
	var out []Todo
	for _, t := range db.sorted("") {
		if t.Status == StatusOpen && t.Due != nil && t.Due.Before(now) {
			out = append(out, t)
		}
	}
	return out
}

func (db *DB) PurgeClosed(ctx context.Context, before time.Time) (int, error) {
	db.mu.Lock()
	defer db.mu.Unlock()
	n := 0
	for id, t := range db.todos {
		if t.Closed != nil && t.Closed.Before(before) {
			delete(db.todos, id)
			n++
		}
	}
	return n, nil
}

func (db *DB) sorted(org string) []Todo {
	db.mu.Lock()
	defer db.mu.Unlock()
	var out []Todo
	for _, t := range db.todos {
		if org == "" || t.Org == org {
			out = append(out, t)
		}
	}
	slices.SortFunc(out, func(a, b Todo) int { return strings.Compare(a.ID, b.ID) })
	return out
}
