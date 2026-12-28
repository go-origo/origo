package cache

import (
	"context"
	"strconv"
	"time"
)

// NewMemory lets the external tests run the store contract on the memory driver.
func NewMemory(now func() time.Time) Store { return newMemory(clockOf(now), DefaultMaxEntries) }

// NewFailover is the store of the failover driver over stores, named 0, 1 and so on.
func NewFailover(stores ...Store) Store {
	f := &failover{}
	for i, s := range stores {
		f.members = append(f.members, &member{name: strconv.Itoa(i), state: &state{store: s, now: clockOf(nil)}})
	}
	return f
}

// StoreOf returns the store behind Use(name) in the app of ctx.
func StoreOf(ctx context.Context, name string) (Store, error) {
	s, err := Use(name).state(ctx)
	if err != nil {
		return nil, err
	}
	return s.store, nil
}
