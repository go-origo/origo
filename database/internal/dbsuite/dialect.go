package dbsuite

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/core"
	db "github.com/go-origo/origo/database"
	"github.com/go-origo/origo/database/dbtest"
	"github.com/go-origo/origo/database/model"
	"github.com/go-origo/origo/database/schema"
)

// The behaviour the dialects must share where their SQL differs.

func testLocksOffsetsAndLike(t *testing.T, tg Target) {
	p := NewApp(t, tg, 2)
	err := p.Run(func(ctx context.Context) error {
		for _, title := range []string{"Alpha", "beta", "Gamma"} {
			if err := model.Create(ctx, &Post{Title: title}); err != nil {
				return err
			}
		}
		// LIKE matches case on both.
		for _, c := range []struct {
			pred db.Predicate
			want int64
		}{
			{db.Like("title", "a%"), 0},
			{db.StartsWith("title", "A"), 1},
			{db.Contains("title", "ET"), 0},
			{db.EndsWith("title", "ma"), 1},
			{db.Contains("title", "_"), 0},
		} {
			if n, err := db.Table("posts").Where(c.pred).Count(ctx); err != nil || n != c.want {
				t.Errorf("count = %d, %v, want %d", n, err, c.want)
			}
		}
		// OFFSET without LIMIT.
		rest, err := model.Query[Post]().OrderBy("id").Offset(1).Get(ctx)
		if err != nil || len(rest) != 2 || rest[0].Title != "beta" {
			t.Errorf("offset: %v %+v", err, rest)
		}
		var titles []string
		if err := db.Table("posts").Select("title").OrderBy("id").Offset(2).Get(ctx, &titles); err != nil || !slices.Equal(titles, []string{"Gamma"}) {
			t.Errorf("table offset: %v %v", err, titles)
		}
		if ok, err := db.Table("posts").Offset(3).Exists(ctx); err != nil || ok {
			t.Errorf("exists past the end: %v %v", ok, err)
		}
		// A locking read needs a transaction on both.
		if _, err := model.Query[Post]().ForUpdate().First(ctx); !errors.Is(err, db.ErrInvalidQuery) {
			t.Errorf("lock outside a transaction: %v", err)
		}
		return db.Transaction(ctx, func(ctx context.Context) error {
			first, err := model.Query[Post]().OrderBy("id").ForUpdate().SkipLocked().First(ctx)
			if err != nil || first.Title != "Alpha" {
				t.Errorf("for update skip locked: %v %+v", err, first)
			}
			var shared []string
			if err := db.Table("posts").Select("title").Where(db.Eq("published", false)).OrderBy("id").ForShare().Get(ctx, &shared); err != nil || len(shared) != 3 {
				t.Errorf("for share: %v %v", err, shared)
			}
			first.Votes = 7
			return model.Save(ctx, &first)
		})
	})
	if err != nil {
		t.Fatal(err)
	}
}

// testConstraintStates checks that constraint violations report the same
// SQLSTATE, and unique ones db.ErrConflict, on every dialect.
func testConstraintStates(t *testing.T, tg Target) {
	p := NewApp(t, tg, 2)
	err := p.Run(func(ctx context.Context) error {
		if err := schema.Create(ctx, "authors", func(t *schema.Blueprint) {
			t.ID()
			t.String("name", 8).Unique()
		}); err != nil {
			return err
		}
		if _, err := db.Exec(ctx, `CREATE TABLE books (id bigint PRIMARY KEY, author_id bigint NOT NULL REFERENCES authors (id), pages integer CHECK (pages > 0))`); err != nil {
			return err
		}
		if err := db.Table("authors").Insert(ctx, db.Values{"name": "ann"}); err != nil {
			return err
		}
		var id int64
		if err := db.SelectOne(ctx, &id, "SELECT id FROM authors"); err != nil {
			return err
		}
		state := func(err error) string {
			e, ok := errors.AsType[*db.Error](err)
			if !ok {
				return "no *db.Error: " + errString(err)
			}
			return e.SQLState
		}
		for _, c := range []struct {
			name     string
			err      error
			state    string
			conflict bool
		}{
			{"unique", db.Table("authors").Insert(ctx, db.Values{"name": "ann"}), "23505", true},
			{"primary key", db.Table("books").Insert(ctx, db.Values{"id": 1, "author_id": id, "pages": 1}), "", false},
			{"primary key again", db.Table("books").Insert(ctx, db.Values{"id": 1, "author_id": id, "pages": 1}), "23505", true},
			{"foreign key", db.Table("books").Insert(ctx, db.Values{"id": 2, "author_id": id + 100, "pages": 1}), "23503", false},
			{"not null", db.Table("books").Insert(ctx, db.Values{"id": 3, "author_id": nil, "pages": 1}), "23502", false},
			{"check", db.Table("books").Insert(ctx, db.Values{"id": 4, "author_id": id, "pages": 0}), "23514", false},
		} {
			switch {
			case c.state == "" && c.err != nil:
				t.Errorf("%s: %v", c.name, c.err)
			case c.state != "" && state(c.err) != c.state:
				t.Errorf("%s: SQLSTATE %q, want %s (%v)", c.name, state(c.err), c.state, c.err)
			case errors.Is(c.err, db.ErrConflict) != c.conflict:
				t.Errorf("%s: conflict = %v", c.name, c.err)
			}
		}
		// Inside a transaction a failed statement in a savepoint leaves the
		// transaction usable.
		return db.Transaction(ctx, func(ctx context.Context) error {
			err := db.Transaction(ctx, func(ctx context.Context) error {
				return db.Table("authors").Insert(ctx, db.Values{"name": "ann"})
			})
			if !errors.Is(err, db.ErrConflict) {
				t.Errorf("savepoint conflict: %v", err)
			}
			return db.Table("authors").Insert(ctx, db.Values{"name": "bob"})
		})
	})
	if err != nil {
		t.Fatal(err)
	}
	var n int64
	if err := p.Run(func(ctx context.Context) error { return db.SelectOne(ctx, &n, "SELECT count(*) FROM authors") }); err != nil || n != 2 {
		t.Fatalf("authors = %d, %v", n, err)
	}
}

func errString(err error) string {
	if err == nil {
		return "nil"
	}
	return err.Error()
}

type Gadget struct {
	ID        int64
	Code      string
	Name      string
	Active    bool
	Weight    float64
	Spec      map[string]int `db:",json"`
	Blob      []byte
	CreatedAt time.Time
	UpdatedAt time.Time
}

// testSchemaTypes checks that every blueprint type round-trips and keeps
// what its PostgreSQL type enforces.
func testSchemaTypes(t *testing.T, tg Target) {
	p := NewApp(t, tg, 2)
	err := p.Run(func(ctx context.Context) error {
		if err := schema.Create(ctx, "gadgets", func(t *schema.Blueprint) {
			t.ID()
			t.UUID("code").Unique()
			t.String("name", 5)
			t.Boolean("active").Default(true)
			t.Float("weight").Default(1.5)
			t.JSON("spec")
			t.Binary("blob").Nullable()
			t.Timestamps()
			t.Index("active", "weight")
		}); err != nil {
			return err
		}
		g := Gadget{Code: "0b9f3a1e-2c4d-4e5f-8a6b-7c8d9e0f1a2b", Name: "box", Weight: 2.25, Spec: map[string]int{"a": 1}, Blob: []byte{0, 255}}
		if err := model.Create(ctx, &g); err != nil {
			return err
		}
		got, err := model.Find[Gadget](ctx, g.ID)
		if err != nil {
			return err
		}
		if got.Code != g.Code || got.Name != "box" || got.Weight != 2.25 || got.Spec["a"] != 1 || string(got.Blob) != "\x00\xff" ||
			!got.CreatedAt.Equal(g.CreatedAt) || got.CreatedAt.IsZero() {
			t.Errorf("round trip: %+v, created %+v", got, g)
		}
		var defaults struct {
			Active    bool
			Weight    float64
			CreatedAt time.Time
		}
		if err := db.Table("gadgets").Insert(ctx, db.Values{"code": "1b9f3a1e-2c4d-4e5f-8a6b-7c8d9e0f1a2b", "name": "d", "spec": "{}"}); err != nil {
			return err
		}
		if err := db.Table("gadgets").Select("active", "weight", "created_at").Where(db.Eq("name", "d")).First(ctx, &defaults); err != nil {
			return err
		}
		if !defaults.Active || defaults.Weight != 1.5 || time.Since(defaults.CreatedAt).Abs() > time.Hour {
			t.Errorf("defaults: %+v", defaults)
		}
		// Ordering by a timestamp follows time on both.
		later := g
		later.ID, later.Code, later.CreatedAt = 0, "2b9f3a1e-2c4d-4e5f-8a6b-7c8d9e0f1a2b", time.Time{}
		if err := model.Create(ctx, &later); err != nil {
			return err
		}
		newest, err := model.Query[Gadget]().Where(db.GTE("created_at", g.CreatedAt)).OrderByDesc("created_at").OrderByDesc("id").First(ctx)
		if err != nil || newest.ID != later.ID {
			t.Errorf("newest = %+v, %v", newest, err)
		}
		for name, values := range map[string]db.Values{
			"too long":   {"code": "3b9f3a1e-2c4d-4e5f-8a6b-7c8d9e0f1a2b", "name": "toolong", "spec": "{}"},
			"bad uuid":   {"code": "not-a-uuid", "name": "x", "spec": "{}"},
			"bad json":   {"code": "4b9f3a1e-2c4d-4e5f-8a6b-7c8d9e0f1a2b", "name": "x", "spec": "{"},
			"bad bool":   {"code": "5b9f3a1e-2c4d-4e5f-8a6b-7c8d9e0f1a2b", "name": "x", "spec": "{}", "active": 2},
			"null value": {"code": "6b9f3a1e-2c4d-4e5f-8a6b-7c8d9e0f1a2b", "name": nil, "spec": "{}"},
		} {
			err := db.Transaction(ctx, func(ctx context.Context) error {
				return db.Table("gadgets").Insert(ctx, values)
			})
			if err == nil {
				t.Errorf("%s accepted", name)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// testNamedConnections checks that a named connection is a database of its
// own, isolated by dbtest like the default one.
func testNamedConnections(t *testing.T, tg Target) {
	opts, d := dbtest.Isolate(t, origo.Options[core.App]{
		Env: origo.NewEnv(map[string]string{"DATABASE_URL": tg.URL, "DATABASE_CONNECTIONS": "reports", "DATABASE_REPORTS_URL": tg.URL}),
		Configure: func(cfg *origo.Config, _ *origo.Env) {
			origo.Section[db.Config](cfg).Drivers = []db.Driver{tg.Driver}
		},
	})
	app, err := origo.New(opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = app.Close(context.Background()) })
	err = d.Run(func(ctx context.Context) error {
		reports := db.Connection(ctx, "reports")
		for _, c := range []context.Context{ctx, reports} {
			if err := schema.Create(c, "notes", func(t *schema.Blueprint) { t.ID(); t.Text("body") }); err != nil { //nolint:contextcheck // db.Connection derives c from ctx
				return err
			}
		}
		if err := db.Table("notes").Insert(reports, db.Values{"body": "r"}); err != nil {
			return err
		}
		mainN, err := db.Table("notes").Count(ctx)
		if err != nil {
			return err
		}
		repN, err := db.Table("notes").Count(reports)
		if err != nil || mainN != 0 || repN != 1 {
			t.Errorf("default %d, reports %d, %v", mainN, repN, err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

type Stamp struct {
	ID   int64
	Note string
	At   time.Time
}

// testDefaultNowRoundTrip checks that a DefaultNow value read back and bound
// again matches its own row, and that a cursor over it advances: SQLite
// compares the text, so the default must write the driver's layout, trailing
// zeros of the fraction included. About one row in ten ends in a 0 millisecond.
func testDefaultNowRoundTrip(t *testing.T, tg Target) {
	p := NewApp(t, tg, 2)
	const rows = 150
	err := p.Run(func(ctx context.Context) error {
		if err := schema.Create(ctx, "stamps", func(t *schema.Blueprint) { t.ID(); t.Text("note"); t.Timestamp("at").DefaultNow() }); err != nil {
			return err
		}
		for range rows {
			if err := db.Table("stamps").Insert(ctx, db.Values{"note": "n"}); err != nil {
				return err
			}
			time.Sleep(time.Millisecond)
		}
		all, err := model.Query[Stamp]().OrderBy("id").Get(ctx)
		if err != nil {
			return err
		}
		for _, s := range all {
			n, err := db.Table("stamps").Where(db.Eq("at", s.At)).Where(db.Eq("id", s.ID)).Count(ctx)
			if err != nil {
				return err
			}
			if n != 1 {
				t.Errorf("row %d at %v: Where(at = value read back) matched %d rows", s.ID, s.At, n)
			}
		}
		seen := map[int64]int{}
		token := ""
		for range rows {
			cp, err := model.Query[Stamp]().OrderBy("at").OrderBy("id").CursorPaginate(ctx, db.Cursor(token, 7))
			if err != nil {
				return err
			}
			for _, s := range cp.Data {
				seen[s.ID]++
			}
			if !cp.HasMore {
				break
			}
			token = cp.NextCursor
		}
		if len(seen) != rows {
			t.Errorf("cursor pages saw %d of %d rows", len(seen), rows)
		}
		for id, c := range seen {
			if c != 1 {
				t.Errorf("cursor pages returned row %d %d times", id, c)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
