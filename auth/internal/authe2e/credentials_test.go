package authe2e_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/auth"
	db "github.com/go-origo/origo/database"
	"github.com/go-origo/origo/database/model"
	"github.com/go-origo/origo/hash"
	origotest "github.com/go-origo/origo/testing"

	"github.com/go-origo/origo/auth/internal/authe2e/models"
)

func TestRememberTokenLeavesUpdatedAt(t *testing.T) {
	clock := origotest.FreezeTime(time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC))
	e := start(t, setup{options: []origotest.Option{origotest.WithClock(clock)}})
	old := e.reload(e.ana)
	clock.Travel(time.Hour)
	edited := old
	e.db(func(ctx context.Context) error { return model.Update(ctx, &edited, db.Values{"name": "Anna"}) })
	want := e.reload(e.ana).UpdatedAt
	if want.Equal(old.UpdatedAt) {
		t.Fatal("the edit did not set updated_at")
	}
	clock.Travel(time.Hour)
	for _, u := range []models.User{old, {ID: old.ID}} {
		e.db(func(ctx context.Context) error {
			return auth.ModelUsers[models.User]{}.UpdateRememberToken(ctx, &u, "token")
		})
		if got := e.reload(e.ana); !got.UpdatedAt.Equal(want) || got.AuthRememberToken() != "token" || got.Name != "Anna" {
			t.Errorf("user = %+v, want updated_at %v", got, want)
		}
	}
}

// The time of a refused login must not tell an account whose password column holds a
// marker, such as "!", from one that does not exist.
func TestUnreadableHashTakesAsLong(t *testing.T) {
	const cost = 10
	e := start(t, setup{configure: func(c *origo.Config, _ *auth.Config) { origo.Section[hash.Config](c).Bcrypt.Cost = cost }})
	fastest := func(login string) time.Duration {
		best := time.Hour
		for range 3 {
			e.db(func(ctx context.Context) error {
				began := time.Now()
				user, err := auth.Validate[models.User](ctx, login, "wrong")
				if user != nil {
					t.Error("a wrong password logged in")
				}
				best = min(best, time.Since(began))
				return err
			})
		}
		return best
	}
	h, err := bcrypt.GenerateFromPassword([]byte(password), cost)
	if err != nil {
		t.Fatal(err)
	}
	e.db(func(ctx context.Context) error { return model.Update(ctx, &e.ana, db.Values{"password": string(h)}) })
	wrong := fastest("ana@example.com")
	for _, stored := range []string{"", "!", "$2a$"} {
		e.db(func(ctx context.Context) error { return model.Update(ctx, &e.bob, db.Values{"password": stored}) })
		if got := fastest("bob@example.com"); got < wrong/3 {
			t.Errorf("password column %q: %v, a wrong password: %v", stored, got, wrong)
		}
	}
}

// Another value the app encrypted with HASH_KEY is not a remember cookie.
func TestRememberCookieIsBoundToItsName(t *testing.T) {
	e := start(t, setup{})
	e.browser().login(true).send("GET /me").OK()
	ana := e.reload(e.ana)
	plain, err := json.Marshal(map[string]any{"id": "1", "token": ana.AuthRememberToken(), "expires": time.Now().Add(time.Hour).Unix(), "fingerprint": fingerprint(ana.Password)})
	if err != nil {
		t.Fatal(err)
	}
	for prefix, status := range map[string]int{"": 401, "other|": 401, "remember_web|": 200} {
		var sealed []byte
		e.db(func(ctx context.Context) (err error) {
			sealed, err = hash.Encrypt(ctx, append([]byte(prefix), plain...))
			return err
		})
		e.HTTP("GET /me", origotest.Cookie(&http.Cookie{Name: rememberCookie, Value: base64.RawURLEncoding.EncodeToString(sealed)})).Status(status)
	}
}
