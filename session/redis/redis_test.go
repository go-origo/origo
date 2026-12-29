package redis_test

import (
	"context"
	"crypto/rand"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	goredis "github.com/redis/go-redis/v9"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/session"
	"github.com/go-origo/origo/session/redis"
	"github.com/go-origo/origo/session/sessiontest"
	origotest "github.com/go-origo/origo/testing"
	"github.com/go-origo/origo/web"
)

// testURL is the server of the integration tests, which skip without it.
func testURL(t *testing.T) string {
	t.Helper()
	url := os.Getenv("ORIGO_TEST_REDIS_URL")
	if url == "" {
		t.Skip("ORIGO_TEST_REDIS_URL is not set")
	}
	return url
}

func testClient(t *testing.T) *goredis.Client {
	t.Helper()
	opts, err := goredis.ParseURL(testURL(t))
	if err != nil {
		t.Fatal("ORIGO_TEST_REDIS_URL is not valid")
	}
	client := goredis.NewClient(opts)
	t.Cleanup(func() { _ = client.Close() })
	return client
}

func TestURL(t *testing.T) {
	for _, url := range []string{"", "http://hunter2@host", "redis://u:hunter2@host:port/x"} {
		_, err := redis.Driver.Open(url, "")
		if verr := redis.Driver.Validate(url); err == nil || verr == nil || strings.Contains(err.Error()+verr.Error(), "hunter2") {
			t.Errorf("Open(%q) = %v, Validate = %v, want errors that do not quote it", url, err, verr)
		}
	}
	if err := redis.Driver.Validate("rediss://u:p@host:6379/1"); err != nil {
		t.Error(err)
	}
}

func TestStore(t *testing.T) {
	client := testClient(t)
	sessiontest.Run(t, func(t *testing.T) session.Store { return redis.NewStore(client, t.Name()+":") })
}

func TestExpiry(t *testing.T) {
	client, id := testClient(t), rand.Text()
	s := redis.NewStore(client, "expiry:")
	now := time.Now()
	rec := session.Record{Payload: []byte("x"), LastActivity: now, ExpiresAt: now.Add(time.Hour)}
	if err := s.Create(t.Context(), id, rec); err != nil {
		t.Fatal(err)
	}
	if d := client.PTTL(t.Context(), "expiry:session:"+id).Val(); d <= 59*time.Minute || d > time.Hour {
		t.Errorf("TTL after Create = %s", d)
	}
	rec.ExpiresAt = now.Add(50 * time.Millisecond)
	if ok, err := s.Update(t.Context(), id, rec); !ok || err != nil {
		t.Fatalf("Update = %v, %v", ok, err)
	}
	time.Sleep(100 * time.Millisecond)
	if _, ok, err := s.Read(t.Context(), id); ok || err != nil {
		t.Errorf("Read after the expiry = %v, %v", ok, err)
	}
}

// Two instances of an app share sessions; an app with another prefix does not.
func TestInstancesShareSessions(t *testing.T) {
	url, prefix := testURL(t), rand.Text()+":"
	instance := func(prefix string) *origotest.Client {
		return origotest.New(t, origo.Options[core.App]{
			Env:    origo.NewEnv(map[string]string{"SESSION_DRIVER": "redis", "SESSION_URL": url, "SESSION_PREFIX": prefix}),
			Config: origo.Config{Channels: []core.Channel{web.New(web.Config{})}},
			Configure: func(cfg *origo.Config, _ *origo.Env) {
				origo.Section[session.Config](cfg).Drivers = []session.Driver{redis.Driver}
			},
			Register: func(a *core.App) {
				a.HTTP("POST /login").Command(func(ctx context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
					if err := session.SetUser(ctx, "7"); err != nil {
						t.Error(err)
					}
					return core.NoOutput{}, nil
				})
				a.HTTP("POST /logout").Command(func(ctx context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
					if err := session.Invalidate(ctx); err != nil {
						t.Error(err)
					}
					return core.NoOutput{}, nil
				})
				a.HTTP("GET /me").Command(func(ctx context.Context, _ core.NoInput) (struct{ ID string }, core.NoErrors) {
					return struct{ ID string }{session.UserID(ctx)}, nil
				})
			},
		})
	}
	first, second, other := instance(prefix), instance(prefix), instance(prefix+"other:")
	b := sessiontest.NewBrowser(first)
	b.HTTP("POST /login").OK()
	c := &http.Cookie{Name: "origo_session", Value: b.Cookie("origo_session").Value}
	second.HTTP("GET /me", origotest.Cookie(c)).OK().JSON("ID", "7")
	other.HTTP("GET /me", origotest.Cookie(c)).OK().JSON("ID", "")
	second.HTTP("POST /logout", origotest.Cookie(c)).OK()
	b.HTTP("GET /me").OK().JSON("ID", "")
}
