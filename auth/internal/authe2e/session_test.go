package authe2e_test

import (
	"context"
	"errors"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/auth"
	"github.com/go-origo/origo/core"
	db "github.com/go-origo/origo/database"
	"github.com/go-origo/origo/database/model"
	"github.com/go-origo/origo/session"
	sessiondb "github.com/go-origo/origo/session/database"
	origotest "github.com/go-origo/origo/testing"

	"github.com/go-origo/origo/auth/internal/authe2e/models"
	"github.com/go-origo/origo/auth/internal/authe2e/users"
)

func databaseSessions(c *origo.Config, _ *auth.Config) {
	s := origo.Section[session.Config](c)
	s.Driver, s.URL = sessiondb.Driver.Name, ""
}

func TestUpdatePasswordDeletesOtherSessions(t *testing.T) {
	e := start(t, setup{configure: databaseSessions})
	e.db(sessiondb.CreateTable)
	laptop, bob := e.browser().login(true), e.browser()
	e.browser().login(false)
	e.browser().login(true)
	bob.post("POST /login", users.LoginInput{Email: "bob@example.com", Password: password}).OK()
	count := func(user string) (n int64) {
		e.db(func(ctx context.Context) (err error) {
			n, err = db.Table("sessions").Where(db.Eq("user_id", user)).Count(ctx)
			return err
		})
		return n
	}
	if n := count("1"); n != 3 {
		t.Fatalf("Ana has %d sessions", n)
	}
	laptop.post("PUT /password", users.UpdatePasswordInput{CurrentPassword: password, Password: "battery staple"}).OK()
	if a, b := count("1"), count("2"); a != 1 || b != 1 {
		t.Errorf("sessions: %d of Ana's, %d of Bob's", a, b)
	}
	laptop.send("GET /me").OK()
	bob.send("GET /me").OK()
}

type flakyStore struct {
	session.Store
	down atomic.Bool
}

func (s *flakyStore) Read(ctx context.Context, id string) ([]byte, bool, error) {
	if s.down.Load() {
		return nil, false, errors.New("the store is down")
	}
	return s.Store.Read(ctx, id)
}

func TestSessionStoreErrorIsNeverAGuest(t *testing.T) {
	store := &flakyStore{}
	e := start(t, setup{configure: func(c *origo.Config, _ *auth.Config) {
		inner, err := sessiondb.Driver.Open("", "")
		if err != nil {
			t.Fatal(err)
		}
		store.Store = inner
		origo.Section[session.Config](c).Store = store
	}})
	e.db(sessiondb.CreateTable)
	b := e.browser().login(false)
	srv := httptest.NewServer(handler(t, e.app))
	defer srv.Close()
	ana, guest := dial(t, srv, "Cookie: "+sessionCookie+"="+b.jar[sessionCookie].Value), dial(t, srv, "X-None: 1")
	if got := ana.call(t, "posts.get", `{"id":1}`); !strings.Contains(got, `"Hello"`) {
		t.Fatalf("posts.get = %s", got)
	}
	store.down.Store(true)
	for method, input := range map[string]string{"me": `{}`, "posts.get": `{"id":1}`} {
		if got := ana.call(t, method, input); !strings.Contains(got, `"internal"`) {
			t.Errorf("%s = %s", method, got)
		}
	}
	b.send("GET /me").Status(500)
	if got := guest.call(t, "me", `{}`); !strings.Contains(got, `"unauthenticated"`) {
		t.Errorf("a guest's me = %s", got)
	}
	store.down.Store(false)
	if got := ana.call(t, "me", `{}`); !strings.Contains(got, `"Ana"`) {
		t.Errorf("me after the store came back = %s", got)
	}
}

// failNth fails the n-th call after it is set.
type failNth struct{ n atomic.Int64 }

func (f *failNth) err() error {
	if f.n.Add(-1) == 0 {
		return errors.New("down for a moment")
	}
	return nil
}

type failingUsers struct {
	auth.ModelUsers[models.User]
	*failNth
}

func (u failingUsers) Find(ctx context.Context, id string) (*models.User, error) {
	if err := u.err(); err != nil {
		return nil, err
	}
	return u.ModelUsers.Find(ctx, id)
}

type failingStore struct {
	session.Store
	*failNth
}

func (s failingStore) Read(ctx context.Context, id string) ([]byte, bool, error) {
	if err := s.err(); err != nil {
		return nil, false, err
	}
	return s.Store.Read(ctx, id)
}

// A connection whose first check fails is not a guest's: a later check still closes it
// after a password change that this instance never heard of.
func TestFailedFirstCheckDoesNotMakeAGuest(t *testing.T) {
	for name, nth := range map[string]int64{"users": 1, "sessions": 2} { // the handshake reads the session once
		t.Run(name, func(t *testing.T) {
			fail := &failNth{}
			b := &slowBroker{core.NewMemoryBroker(), make(chan struct{})}
			e := start(t, setup{options: []origotest.Option{withBroker(b)}, configure: func(c *origo.Config, a *auth.Config) {
				if name == "users" {
					a.Users = failingUsers{failNth: fail}
					return
				}
				inner, err := sessiondb.Driver.Open("", "")
				if err != nil {
					t.Fatal(err)
				}
				origo.Section[session.Config](c).Store = failingStore{inner, fail}
			}})
			e.db(sessiondb.CreateTable)
			ana := e.browser().login(false)
			srv := httptest.NewServer(handler(t, e.app))
			defer srv.Close()
			fail.n.Store(nth)
			conn := dial(t, srv, "Cookie: "+sessionCookie+"="+ana.jar[sessionCookie].Value)
			for deadline := time.Now().Add(5 * time.Second); fail.n.Load() > 0; time.Sleep(time.Millisecond) {
				if time.Now().After(deadline) {
					t.Fatal("the connection was never checked")
				}
			}
			if got := conn.call(t, "me", `{}`); !strings.Contains(got, `"name":"Ana"`) {
				t.Fatalf("me after the failure = %s", got)
			}
			e.db(func(ctx context.Context) error { return model.Update(ctx, &e.ana, db.Values{"password": "changed"}) })
			close(b.release)
			conn.expectRevoked(t)
		})
	}
}
