package db_test

import (
	"context"
	"database/sql/driver"
	"errors"
	"slices"
	"strings"
	"testing"

	db "github.com/go-origo/origo/database"
	"github.com/go-origo/origo/database/model"
)

// sealed has the methods of hash.Encrypted, which this module cannot import. The
// tests with the real type are in database/internal/sqlitetest.
type sealed struct{ Value string }

type sealKey struct{}

var errSealKey = errors.New("no key in ctx")

func (s sealed) EncryptColumn(ctx context.Context) (string, error) {
	k, _ := ctx.Value(sealKey{}).(string)
	if k == "" {
		return "", errSealKey
	}
	return k + ":" + strings.ToUpper(s.Value), nil
}

func (s *sealed) DecryptColumn(ctx context.Context, stored string) error {
	k, _ := ctx.Value(sealKey{}).(string)
	upper, ok := strings.CutPrefix(stored, k+":")
	if !ok {
		return errSealKey
	}
	s.Value = strings.ToLower(upper)
	return nil
}

func (*sealed) Scan(any) error { return errors.New("no ctx") }

type vault struct {
	ID    int64
	Token sealed
	Note  *sealed
}

func TestEncryptedColumnsUseTheCallersCtx(t *testing.T) {
	stored := func(string, []driver.Value) ([]string, [][]driver.Value, error) {
		return []string{"id", "token", "note"}, [][]driver.Value{{int64(1), []byte("k1:SECRET"), nil}}, nil
	}
	rec := &recorder{query: stored}
	h := newHarness(t, rec, func(c *db.Config) { c.Models = []db.Model{model.Of[vault]()} })
	if err := h.run(func(ctx context.Context) error {
		keyed := context.WithValue(ctx, sealKey{}, "k1")
		v := vault{Token: sealed{"secret"}, Note: &sealed{"note"}}
		if err := model.Create(keyed, &v); err != nil {
			return err
		}
		if got := rec.lastArgs(); !slices.Equal(got, []any{"k1:NOTE", "k1:SECRET"}) {
			t.Errorf("Create binds %v", got)
		}
		if v.Token.Value != "secret" || v.Note != nil {
			t.Errorf("Create refreshed %+v", v)
		}

		// The arguments belong to the caller: a retry must encrypt them again.
		args := []any{sealed{"secret"}, (*sealed)(nil), int64(1)}
		if _, err := db.Exec(keyed, "UPDATE vaults SET token = $1, note = $2 WHERE id = $3", args...); err != nil {
			return err
		}
		if got := rec.lastArgs(); !slices.Equal(got, []any{"k1:SECRET", nil, int64(1)}) {
			t.Errorf("Exec binds %v", got)
		}
		if args[0] != (sealed{"secret"}) || args[1] != (*sealed)(nil) {
			t.Errorf("Exec changed the caller's arguments to %v", args)
		}

		before := len(rec.statements())
		if err := model.Create(ctx, &v); !errors.Is(err, errSealKey) {
			t.Errorf("Create without a key = %v", err)
		}
		if n := len(rec.statements()); n != before {
			t.Error("a write without a key reached the database")
		}
		if got, err := model.Query[vault]().Get(ctx); !errors.Is(err, errSealKey) || got != nil || !strings.Contains(err.Error(), `"token"`) {
			t.Errorf("Get without a key = %v, %v", got, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

type jsonVault struct {
	ID    int64
	Token sealed `db:",json"`
}

func TestEncryptedColumnIsNoJSONColumn(t *testing.T) {
	h := newHarness(t, &recorder{}, nil)
	if err := h.run(func(ctx context.Context) error {
		_, err := model.Query[jsonVault]().Get(ctx)
		return err
	}); !errors.Is(err, db.ErrInvalidModel) || !strings.Contains(err.Error(), "never a json column") {
		t.Errorf("Get = %v", err)
	}
}
