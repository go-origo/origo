package redis_test

import (
	"context"
	"crypto/rand"
	"io"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	goredis "github.com/redis/go-redis/v9"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/cli"
	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/queue"
	"github.com/go-origo/origo/queue/queuetest"
	"github.com/go-origo/origo/queue/redis"
	origotest "github.com/go-origo/origo/testing"
	"github.com/go-origo/origo/web"
)

// servers runs a test on an in-process miniredis, and on the server of
// ORIGO_TEST_REDIS_URL when it is set.
func servers(t *testing.T, f func(t *testing.T, url string)) {
	t.Run("miniredis", func(t *testing.T) {
		m := miniredis.RunT(t)
		// Its keys only expire when told that time passed.
		tick := time.NewTicker(10 * time.Millisecond)
		done := make(chan struct{})
		go func() {
			for {
				select {
				case <-tick.C:
					m.FastForward(10 * time.Millisecond)
				case <-done:
					return
				}
			}
		}()
		t.Cleanup(func() { tick.Stop(); close(done) })
		f(t, "redis://"+m.Addr())
	})
	t.Run("redis", func(t *testing.T) {
		url := os.Getenv("ORIGO_TEST_REDIS_URL")
		if url == "" {
			t.Skip("ORIGO_TEST_REDIS_URL is not set")
		}
		f(t, url)
	})
}

// prefix returns one that no other test uses, whose keys are deleted after the test.
func prefix(t *testing.T, url string) string {
	t.Helper()
	p := "origotest:" + rand.Text() + ":"
	t.Cleanup(func() {
		ctx := context.WithoutCancel(t.Context())
		c := client(t, url)
		for key := range c.Scan(ctx, 0, "{"+p+"*", 1000).Iterator().Vals(ctx) {
			c.Del(ctx, key)
		}
	})
	return p
}

func client(t *testing.T, url string) *goredis.Client {
	t.Helper()
	opts, err := goredis.ParseURL(url)
	if err != nil {
		t.Fatal("ORIGO_TEST_REDIS_URL is not valid")
	}
	c := goredis.NewClient(opts)
	t.Cleanup(func() { _ = c.Close() })
	return c
}

func TestStore(t *testing.T) {
	servers(t, func(t *testing.T, url string) {
		queuetest.Run(t, func(t *testing.T) queue.Store { return redis.NewStore(client(t, url), prefix(t, url)) })
	})
}

// The app of a user of the package.

type welcomeInput struct {
	UserID int `json:"user_id" validate:"required,min=1"`
}

var welcome = queue.Job[welcomeInput]("emails.welcome")

type app struct {
	core.Core[app]
	queue.Queue[app]
}

func register(ctx context.Context, in welcomeInput) (core.NoOutput, core.NoErrors) {
	err := welcome.Dispatch(ctx, in, queue.Unique())
	return core.NoOutput{}, err
}

func bootstrap(env map[string]string, sent *atomic.Int64) origo.Options[app] {
	return origo.Options[app]{
		Env:    origo.NewEnv(env),
		Config: origo.Config{Channels: []core.Channel{web.New(web.Config{}), cli.New(cli.Config{Out: io.Discard}), queue.New()}},
		Configure: func(cfg *origo.Config, _ *origo.Env) {
			origo.Section[queue.Config](cfg).Drivers = []queue.Driver{redis.Driver}
		},
		Register: func(a *app) {
			a.HTTP("POST /register").Command(register)
			a.QUEUE("emails.welcome", queue.Attempts(5)).Command(func(_ context.Context, in welcomeInput) (core.NoOutput, core.NoErrors) {
				sent.Add(int64(in.UserID))
				return core.NoOutput{}, nil
			})
		},
	}
}

func TestUserApp(t *testing.T) {
	servers(t, func(t *testing.T, url string) {
		p := prefix(t, url)
		var sent, other atomic.Int64
		instance := func(prefix string, sent *atomic.Int64) *origotest.Client {
			return origotest.New(t, bootstrap(map[string]string{"QUEUE_DRIVER": "redis", "QUEUE_URL": url, "QUEUE_PREFIX": prefix}, sent))
		}
		first, second := instance(p, &sent), instance(p, &sent)
		neighbor := instance(p+"other:", &other)
		for range 2 {
			first.HTTP("POST /register", origotest.JSON(welcomeInput{UserID: 7})).OK()
		}
		second.CLI("queue:stats").OK().JSON("queues.0.waiting", 1)
		neighbor.CLI("queue:work", "--stop-when-empty").OK()
		if sent.Load() != 0 || other.Load() != 0 {
			t.Error("a job ran before its worker, or in an app with another prefix")
		}
		second.CLI("queue:work", "--stop-when-empty").OK()
		if sent.Load() != 7 {
			t.Errorf("the job ran for user %d", sent.Load())
		}
	})
}

// TestUserAppWithoutRedis is a laptop: only the environment differs.
func TestUserAppWithoutRedis(t *testing.T) {
	var sent atomic.Int64
	c := origotest.New(t, bootstrap(map[string]string{"QUEUE_DRIVER": "sync"}, &sent))
	c.HTTP("POST /register", origotest.JSON(welcomeInput{UserID: 7})).OK()
	if sent.Load() != 7 {
		t.Errorf("the job ran for user %d", sent.Load())
	}
}

// TestUserAppRecordsJobs is the user's own test, with the driver of production and no server.
func TestUserAppRecordsJobs(t *testing.T) {
	var sent atomic.Int64
	o, jobs := queuetest.Isolate(bootstrap(map[string]string{"QUEUE_DRIVER": "redis", "QUEUE_URL": "redis://127.0.0.1:1/0"}, &sent))
	origotest.New(t, o).HTTP("POST /register", origotest.JSON(welcomeInput{UserID: 7})).OK()
	queuetest.AssertDispatched(t, jobs, welcome, func(in welcomeInput) bool { return in.UserID == 7 })
	if r := queuetest.Attempt(t, jobs, welcome, welcomeInput{UserID: 7}); r.Outcome != queue.Succeeded || sent.Load() != 7 {
		t.Errorf("Attempt = %+v, sent for user %d", r, sent.Load())
	}
}

// TestShortOutage: a job runs once although the server is away when it ends.
func TestShortOutage(t *testing.T) {
	m := miniredis.RunT(t)
	var runs atomic.Int64
	o := bootstrap(map[string]string{"QUEUE_DRIVER": "redis", "QUEUE_URL": "redis://" + m.Addr(), "QUEUE_POLL_INTERVAL": "100ms"}, nil)
	o.Register = func(a *app) {
		a.HTTP("POST /register").Command(register)
		a.QUEUE("emails.welcome", queue.Attempts(1)).Command(func(context.Context, welcomeInput) (core.NoOutput, core.NoErrors) {
			runs.Add(1)
			m.SetError("LOADING Redis is loading the dataset in memory")
			time.AfterFunc(500*time.Millisecond, func() { m.SetError("") })
			return core.NoOutput{}, nil
		})
	}
	c := origotest.New(t, o)
	c.HTTP("POST /register", origotest.JSON(welcomeInput{UserID: 7})).OK()
	c.CLI("queue:work", "--stop-when-empty").OK()
	c.CLI("queue:stats").OK().JSON("queues.0.failed", 0).JSON("queues.0.running", 0)
	if runs.Load() != 1 {
		t.Errorf("the job ran %d times", runs.Load())
	}
}

func TestInvalidURL(t *testing.T) {
	for _, url := range []string{"http://ada:s3cret@host", "redis://ada:s3cret@host:port", "redis://:s3cret@host/%zz", "s3cret"} {
		_, err := origo.New(bootstrap(map[string]string{"QUEUE_DRIVER": "redis", "QUEUE_URL": url}, nil))
		if err == nil || strings.Contains(err.Error(), "s3cret") || !strings.Contains(err.Error(), "QUEUE_URL") {
			t.Errorf("New = %v, want an error that names QUEUE_URL and hides it", err)
		}
	}
}

// Starting an app never connects, so route:list and the like work without Redis; a
// dispatch and a worker do.
func TestServerDown(t *testing.T) {
	a, err := origo.New(bootstrap(map[string]string{"QUEUE_DRIVER": "redis", "QUEUE_URL": "redis://127.0.0.1:1/0"}, nil))
	if err != nil {
		t.Fatalf("New without a server = %v, want it to start", err)
	}
	t.Cleanup(func() { _ = a.Close(context.Background()) })
	if err := a.Exec(t.Context(), "queue:work"); err == nil {
		t.Error("queue:work ran without a server")
	}
}
