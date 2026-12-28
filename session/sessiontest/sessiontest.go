// Package sessiontest helps test commands that use origo/session, and stores.
//
// Browser keeps cookies between the HTTP requests of an origotest client; Start gives
// a direct Call a session. Pass the context from Start to the assertions:
//
//	ctx := sessiontest.Start(t, map[string]any{"cart": 3})
//	if _, err := checkout.Call(ctx, in); err != nil { ... }
//	sessiontest.AssertHas(ctx, t, "order")
package sessiontest

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/go-origo/origo/session"
	"github.com/go-origo/origo/session/internal/testhook"
	origotest "github.com/go-origo/origo/testing"
)

// Start returns t's ctx with a new session that holds values, for a direct Call. The
// session lives in the ctx only: nothing loads or saves it.
func Start(t testing.TB, values map[string]any) context.Context {
	t.Helper()
	ctx, err := testhook.Start(t.Context(), values)
	if err != nil {
		t.Fatal(err)
	}
	return ctx
}

// Browser sends the requests of one browser: each carries the cookies that the
// responses before it set. It ignores their attributes, so a Secure cookie works over
// the client's plain HTTP.
type Browser struct {
	client  *origotest.Client
	cookies map[string]*http.Cookie
}

// NewBrowser returns a browser without cookies.
func NewBrowser(c *origotest.Client) *Browser {
	return &Browser{client: c, cookies: map[string]*http.Cookie{}}
}

// HTTP is Client.HTTP with the cookies of the browser.
func (b *Browser) HTTP(target string, opts ...origotest.RequestOption) *origotest.Result {
	for _, c := range b.cookies {
		opts = append(opts, origotest.Cookie(&http.Cookie{Name: c.Name, Value: c.Value})) //nolint:gosec // G124: a request cookie has no attributes
	}
	res := b.client.HTTP(target, opts...)
	for _, c := range (&http.Response{Header: res.Headers}).Cookies() {
		if c.MaxAge < 0 {
			delete(b.cookies, c.Name)
		} else {
			b.cookies[c.Name] = c
		}
	}
	return res
}

// Cookie returns the last cookie called name, with its attributes, or nil.
func (b *Browser) Cookie(name string) *http.Cookie { return b.cookies[name] }

// Run checks that the stores newStore returns follow the contract of session.Store, and
// that of session.UserSessions if they implement it.
// Each subtest uses IDs of its own, so they may share what is behind the store.
func Run(t *testing.T, newStore func(t *testing.T) session.Store) {
	t.Helper()
	record := func(payload string) session.Record {
		now := time.Now().UTC()
		return session.Record{
			Payload: []byte(payload), UserID: "7", IP: "192.0.2.1", UserAgent: "test",
			CreatedAt: now, LastActivity: now, ExpiresAt: now.Add(time.Hour),
		}
	}
	newID := func() string {
		raw := make([]byte, 32)
		_, _ = rand.Read(raw)
		return hex.EncodeToString(raw)
	}
	setup := func(t *testing.T) (session.Store, string) {
		id := newID()
		s := newStore(t)
		t.Cleanup(func() { _, _ = s.Delete(context.Background(), id) })
		return s, id
	}
	want := func(t *testing.T, s session.Store, id, payload string, ok bool) {
		t.Helper()
		got, found, err := s.Read(t.Context(), id)
		if err != nil || found != ok || !bytes.Equal(got, []byte(payload)) {
			t.Errorf("Read = %q, %v, %v, want %q, %v", got, found, err, payload, ok)
		}
	}
	t.Run("missing", func(t *testing.T) {
		s, id := setup(t)
		want(t, s, id, "", false)
		if ok, err := s.Update(t.Context(), id, record("x")); ok || err != nil {
			t.Errorf("Update of a missing session = %v, %v", ok, err)
		}
		want(t, s, id, "", false)
		if ok, err := s.Delete(t.Context(), id); ok || err != nil {
			t.Errorf("Delete of a missing session = %v, %v", ok, err)
		}
	})
	t.Run("create, update, delete", func(t *testing.T) {
		s, id := setup(t)
		const binary = "\x00\xff{\"a\":'1'}\n"
		if err := s.Create(t.Context(), id, record(binary)); err != nil {
			t.Fatal(err)
		}
		want(t, s, id, binary, true)
		rec := record("second")
		rec.UserID, rec.IP, rec.UserAgent = "", "", ""
		for range 2 { // the same record twice still finds the session
			if ok, err := s.Update(t.Context(), id, rec); !ok || err != nil {
				t.Fatalf("Update = %v, %v", ok, err)
			}
		}
		want(t, s, id, "second", true)
		if ok, err := s.Delete(t.Context(), id); !ok || err != nil {
			t.Fatalf("Delete = %v, %v", ok, err)
		}
		want(t, s, id, "", false)
		if ok, err := s.Update(t.Context(), id, record("third")); ok || err != nil {
			t.Errorf("Update after Delete = %v, %v", ok, err)
		}
		want(t, s, id, "", false)
	})
	t.Run("only one request can retire an ID", func(t *testing.T) {
		s, id := setup(t)
		if err := s.Create(t.Context(), id, record("old")); err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		winners := make(chan bool, 8)
		for range cap(winners) {
			wg.Go(func() {
				ok, err := s.Delete(t.Context(), id)
				if err != nil {
					t.Error(err)
				}
				if ok {
					winners <- true
				}
			})
		}
		wg.Wait()
		if len(winners) != 1 {
			t.Errorf("%d requests retired the same ID", len(winners))
		}
	})
	t.Run("a concurrent update does not bring back a deleted session", func(t *testing.T) {
		s, id := setup(t)
		if err := s.Create(t.Context(), id, record("first")); err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		for range 8 {
			wg.Go(func() {
				for range 5 {
					if _, err := s.Update(t.Context(), id, record("again")); err != nil {
						t.Error(err)
					}
				}
			})
		}
		if _, err := s.Delete(t.Context(), id); err != nil {
			t.Error(err)
		}
		wg.Wait()
		want(t, s, id, "", false)
	})
	t.Run("the other sessions of a user", func(t *testing.T) {
		s, id := setup(t)
		users, ok := s.(session.UserSessions)
		if !ok {
			t.Skip("not a session.UserSessions")
		}
		user := rand.Text()
		ids := []string{id, newID(), newID(), newID()}
		for i, id := range ids {
			rec := record("x")
			if rec.UserID = user; i == 3 {
				rec.UserID = user + "8"
			}
			t.Cleanup(func() { _, _ = s.Delete(context.Background(), id) })
			if err := s.Create(t.Context(), id, rec); err != nil {
				t.Fatal(err)
			}
		}
		for range 2 { // there may be none
			if err := users.DestroyOthers(t.Context(), user, id); err != nil {
				t.Fatal(err)
			}
		}
		want(t, s, ids[0], "x", true)
		want(t, s, ids[1], "", false)
		want(t, s, ids[2], "", false)
		want(t, s, ids[3], "x", true)
		if err := users.DestroyOthers(t.Context(), user, ""); err != nil { // spares none
			t.Fatal(err)
		}
		want(t, s, ids[0], "", false)
		want(t, s, ids[3], "x", true)
	})
}

// AssertHas checks that key exists in the session.
func AssertHas(ctx context.Context, t testing.TB, key string) {
	t.Helper()
	if session.Missing(ctx, key) {
		t.Errorf("session: missing key %q", key)
	}
}

// AssertFlashed checks that key will be available on the next request.
func AssertFlashed(ctx context.Context, t testing.TB, key string) {
	t.Helper()
	if ok, _, _ := testhook.Inspect(ctx, key); !ok {
		t.Errorf("session: %q was not flashed", key)
	}
}

// AssertRegenerated checks that the ID changed since Start.
func AssertRegenerated(ctx context.Context, t testing.TB) {
	t.Helper()
	if _, ok, _ := testhook.Inspect(ctx, ""); !ok {
		t.Error("session: ID was not regenerated")
	}
}

// AssertInvalidated checks that Invalidate ran since Start.
func AssertInvalidated(ctx context.Context, t testing.TB) {
	t.Helper()
	if _, _, ok := testhook.Inspect(ctx, ""); !ok {
		t.Error("session: was not invalidated")
	}
}
