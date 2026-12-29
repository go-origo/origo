// Package redis is the Redis driver of origo/queue, on go-redis: jobs in a server of their
// own, for many of them or for an app without a SQL database. List it in bootstrap:
//
//	import _ "github.com/go-origo/origo/queue/redis" // in bootstrap
//
// and set QUEUE_DRIVER=redis and QUEUE_URL=redis://user:password@host:6379/0, or rediss://
// for TLS. The query takes the options of go-redis's ParseURL, such as pool_size. Jobs,
// routes and tests stay as they are, and without QUEUE_DRIVER=redis a local app needs no
// Redis. It works with Redis 5 or later, and Valkey. For a cluster or Sentinel, pass your
// client to NewStore.
//
// # What Redis can't do
//
// A dispatch does not commit with the transaction around it, as one with
// QUEUE_DRIVER=database does. It is sent after the commit, and lost if the process dies in
// between or Redis can't be reached then. Keep QUEUE_DRIVER=database for work that the data
// must not go without. Package queue lists the other differences, such as no Batch.
//
// Redis keeps jobs only as well as it is set up to. Turn on its append-only file, or a
// restart loses what came after the last snapshot, and use a server whose maxmemory-policy
// is noeviction, not one that is also a cache: the worker logs a warning when Redis may
// evict jobs.
//
// # Keys
//
// Every key starts with "{" + QUEUE_PREFIX + "queue}:". Apps and environments that share a
// server, such as production and staging, need different prefixes, such as
// "myapp:production:", or a database number each, or they run each other's jobs. Workers and
// deploy:check warn when QUEUE_PREFIX is not set. The braces keep the keys in one slot
// of a cluster, so that a job and the next one of its chain change together: a cluster
// does not spread the jobs of an app.
//
// It is a separate module, so that go-redis stays out of apps that do not use it.
package redis

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	goredis "github.com/redis/go-redis/v9"

	"github.com/go-origo/origo/queue"
)

// Driver connects origo/queue to Redis.
var Driver = queue.RegisterDriver(queue.Driver{
	Name: "redis",
	Validate: func(url string) error {
		_, err := parse(url)
		return err
	},
	Open: func(url, prefix string) (queue.Store, error) {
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
	// A command that timed out may have run. Sent again, it would store its jobs twice.
	if opts.MaxRetries == 0 {
		opts.MaxRetries = -1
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

// Store is a queue.Store on a Redis server. Each method is one script, on the clock of the
// server.
type Store struct {
	client goredis.UniversalClient
	keys   []string // the start of every key, which also tells a cluster where they are
	warn   sync.Once
}

// NewStore returns a store on a client of yours, for queue.Config.Store, whose keys start
// with "{" + prefix + "queue}:". Give each app and environment on the server its own prefix:
// nothing warns about an empty one here. You close the client, after the app has stopped. Set
// its MaxRetries to -1: a command sent twice can store a job twice.
func NewStore(client goredis.UniversalClient, prefix string) *Store {
	return &Store{client: client, keys: []string{"{" + prefix + "queue}:"}}
}

func (s *Store) run(ctx context.Context, script *goredis.Script, args ...any) *goredis.Cmd {
	return script.Run(ctx, s.client, s.keys, args...)
}

// Push implements queue.Store. The server does nothing else meanwhile, which for 100,000
// jobs is about half a second.
func (s *Store) Push(ctx context.Context, jobs []queue.Record) error {
	return s.run(ctx, push, records(nil, jobs)...).Err()
}

// records appends the arguments of the Lua function store for each job.
func records(args []any, jobs []queue.Record) []any {
	args = slices.Grow(args, 10*len(jobs))
	for _, j := range jobs {
		args = append(args, j.Job, j.Queue, j.Payload, j.Priority, millis(j.At), j.Max,
			j.UniqueKey, millis(j.UniqueUntil), j.DebounceKey, j.DebounceLimit.Milliseconds())
	}
	return args
}

// millis rounds t up to a millisecond, so that a job never runs early. A zero t is 0.
func millis(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.Add(time.Millisecond - 1).UnixMilli()
}

// Reserve implements queue.Store.
func (s *Store) Reserve(ctx context.Context, name string, limit int, lease time.Duration) ([]queue.Reserved, error) {
	s.warn.Do(func() {
		if info, err := s.client.Info(ctx, "memory").Result(); err == nil && evicts(info) {
			slog.WarnContext(ctx, "queue/redis: this server deletes jobs when its memory is full: set its maxmemory-policy to noeviction, or use another one")
		}
	})
	rows, err := s.run(ctx, reserve, name, limit, lease.Milliseconds()).Slice()
	if err != nil {
		return nil, err
	}
	jobs := make([]queue.Reserved, len(rows))
	for i, row := range rows {
		f := fields(row)
		jobs[i] = queue.Reserved{
			ID: f.int(0), Job: f.text(1), Queue: name, Payload: []byte(f.text(2)),
			Attempt: int(f.int(3)), Max: int(f.int(4)), Lease: f.text(5),
		}
	}
	return jobs, nil
}

// evicts reads INFO memory. The other policies only evict keys with an expiry, and a job
// has none.
func evicts(info string) bool {
	return strings.Contains(info, "maxmemory_policy:allkeys-") && !strings.Contains(info, "maxmemory:0\r\n")
}

// row is an array of a script's answer.
type row []any

func fields(v any) row {
	r, _ := v.([]any)
	return r
}

func (r row) text(i int) string {
	if i >= len(r) {
		return ""
	}
	s, _ := r[i].(string)
	return s
}

// int reads a number, which hash fields hold as text.
func (r row) int(i int) int64 {
	if i < len(r) {
		if n, ok := r[i].(int64); ok {
			return n
		}
	}
	n, _ := strconv.ParseInt(r.text(i), 10, 64)
	return n
}

// Renew implements queue.Store.
func (s *Store) Renew(ctx context.Context, job queue.Reserved, lease time.Duration) (bool, error) {
	return s.run(ctx, renew, job.Queue, job.ID, job.Lease, lease.Milliseconds()).Bool()
}

// Settle implements queue.Store.
func (s *Store) Settle(ctx context.Context, job queue.Reserved, end queue.End) (bool, error) {
	args := []any{job.Queue, job.ID, job.Lease, string(end.Outcome), millis(end.At), end.Error}
	return s.run(ctx, settle, records(args, end.Next)...).Bool()
}

// Sizes implements queue.Store.
func (s *Store) Sizes(ctx context.Context) ([]queue.Size, error) {
	rows, err := s.run(ctx, sizes).Slice()
	if err != nil {
		return nil, err
	}
	out := make([]queue.Size, len(rows))
	for i, row := range rows {
		f := fields(row)
		out[i] = queue.Size{Queue: f.text(0), Waiting: f.int(1), Delayed: f.int(2), Running: f.int(3), Failed: f.int(4), Paused: f.int(5) == 1}
	}
	slices.SortFunc(out, func(a, b queue.Size) int { return strings.Compare(a.Queue, b.Queue) })
	return out, nil
}

// Pause implements queue.Store.
func (s *Store) Pause(ctx context.Context, name string, on bool) error {
	if on {
		return s.client.SAdd(ctx, s.keys[0]+"paused", name).Err()
	}
	return s.client.SRem(ctx, s.keys[0]+"paused", name).Err()
}

// Clear implements queue.Store.
func (s *Store) Clear(ctx context.Context, name string) (int64, error) {
	return s.run(ctx, clearQueue, name).Int64()
}

// Failed implements queue.Store.
func (s *Store) Failed(ctx context.Context, limit int) ([]queue.FailedJob, error) {
	rows, err := s.run(ctx, failed, limit).Slice()
	if err != nil {
		return nil, err
	}
	out := make([]queue.FailedJob, len(rows))
	for i, row := range rows {
		f := fields(row)
		out[i] = queue.FailedJob{
			ID: f.int(0), FailedAt: time.UnixMilli(f.int(1)),
			Job: f.text(2), Queue: f.text(3), Attempts: int(f.int(4)), Error: f.text(5),
		}
	}
	return out, nil
}

// Retry implements queue.Store.
func (s *Store) Retry(ctx context.Context, id int64) (queue.RetryOutput, error) {
	counts, err := s.run(ctx, retry, id).Slice()
	n := fields(counts)
	return queue.RetryOutput{Retried: int(n.int(0)), Skipped: int(n.int(1))}, err
}

// Forget implements queue.Store.
func (s *Store) Forget(ctx context.Context, id int64) (bool, error) {
	return s.run(ctx, forget, id).Bool()
}

// Flush implements queue.Store.
func (s *Store) Flush(ctx context.Context, olderThan time.Duration) (int64, error) {
	return s.run(ctx, flush, olderThan.Milliseconds()).Int64()
}
