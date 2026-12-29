// Package redis is the Redis driver of origo/session, on go-redis. Every instance of
// an app that uses the same server shares the sessions:
//
//	import _ "github.com/go-origo/origo/session/redis" // in bootstrap
//
// with SESSION_DRIVER=redis and SESSION_URL=redis://user:password@host:6379/1, or
// rediss:// for TLS. The query takes the options of go-redis's ParseURL, such as
// pool_size. The first request with a session connects. It works with Valkey too. For
// a cluster or Sentinel, pass your client to NewStore.
//
// Keys are SESSION_PREFIX, "session:" and the session's ID, and expire with the
// session. Apps that share a server need different prefixes. A server that evicts
// keys when its memory is full, such as one set up as a cache, logs users out.
//
// It is a separate module, so that go-redis stays out of apps that do not use it.
package redis

import (
	"context"
	"errors"
	"time"

	goredis "github.com/redis/go-redis/v9"

	"github.com/go-origo/origo/session"
)

// Driver connects origo/session to Redis.
var Driver = session.RegisterDriver(session.Driver{
	Name: "redis",
	Validate: func(url string) error {
		_, err := parse(url)
		return err
	},
	Open: func(url, prefix string) (session.Store, error) {
		opts, err := parse(url)
		if err != nil {
			return nil, err
		}
		client := goredis.NewClient(opts)
		return &closingStore{Store: NewStore(client, prefix), client: client}, nil
	},
})

func parse(url string) (*goredis.Options, error) {
	opts, err := goredis.ParseURL(url)
	if err != nil {
		// go-redis's message can quote the URL, password included.
		return nil, errors.New("use redis://user:password@host:6379/0, or rediss:// for TLS")
	}
	opts.ContextTimeoutEnabled = true
	return opts, nil
}

// closingStore owns its client, which the app closes when it stops.
type closingStore struct {
	*Store
	client *goredis.Client
}

// Close closes the connections of the store.
func (s *closingStore) Close() error { return s.client.Close() }

// Store is a session.Store on a Redis server.
type Store struct {
	client goredis.UniversalClient
	prefix string
}

// NewStore returns a store on a client of yours, for session.Config.Store, with the
// prefix SESSION_PREFIX would set. You close the client, after the app has stopped.
func NewStore(client goredis.UniversalClient, prefix string) *Store {
	return &Store{client: client, prefix: prefix + "session:"}
}

// ttl is how long to keep rec: Redis takes at least a millisecond.
func ttl(rec session.Record) time.Duration {
	return max(rec.ExpiresAt.Sub(rec.LastActivity), time.Millisecond)
}

// Read implements session.Store.
func (s *Store) Read(ctx context.Context, id string) ([]byte, bool, error) {
	payload, err := s.client.Get(ctx, s.prefix+id).Bytes()
	if errors.Is(err, goredis.Nil) {
		return nil, false, nil
	}
	return payload, err == nil, err
}

// Create implements session.Store.
func (s *Store) Create(ctx context.Context, id string, rec session.Record) error {
	return s.client.Set(ctx, s.prefix+id, rec.Payload, ttl(rec)).Err()
}

// Update implements session.Store.
func (s *Store) Update(ctx context.Context, id string, rec session.Record) (bool, error) {
	err := s.client.SetArgs(ctx, s.prefix+id, rec.Payload, goredis.SetArgs{Mode: "XX", TTL: ttl(rec)}).Err()
	if errors.Is(err, goredis.Nil) {
		return false, nil
	}
	return err == nil, err
}

// Delete implements session.Store.
func (s *Store) Delete(ctx context.Context, id string) (bool, error) {
	n, err := s.client.Del(ctx, s.prefix+id).Result()
	return n > 0, err
}
