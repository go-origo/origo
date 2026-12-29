package db_test

import (
	"context"
	"database/sql/driver"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/cli"
	"github.com/go-origo/origo/core"
	db "github.com/go-origo/origo/database"
	"github.com/go-origo/origo/database/model"
	"github.com/go-origo/origo/mcp"
	origotest "github.com/go-origo/origo/testing"
	"github.com/go-origo/origo/web"
)

type User struct {
	ID    int64
	Name  string
	Posts []Post `model:"has_many"`
}

type Post struct {
	ID        int64
	UserID    int64
	Title     string
	Published bool
	Votes     int64
	CreatedAt time.Time
	UpdatedAt time.Time
	User      *User     `model:"belongs_to"`
	Comments  []Comment `model:"has_many"`
}

type Comment struct {
	ID     int64
	PostID int64
	UserID int64
	Body   string
	User   *User `model:"belongs_to"`
}

var postCols = []string{"id", "user_id", "title", "published", "votes", "created_at", "updated_at"}

func postRow(id int64, title string) []driver.Value {
	t := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	return []driver.Value{id, int64(1), title, true, int64(5), t, t}
}

func postsRecorder(rows ...[]driver.Value) *recorder {
	return &recorder{query: func(string, []driver.Value) ([]string, [][]driver.Value, error) {
		return postCols, rows, nil
	}}
}

func TestModelGet(t *testing.T) {
	rec := postsRecorder(postRow(1, "a"), postRow(2, "b"))
	h := newHarness(t, rec, func(c *db.Config) {
		c.Models = []db.Model{model.Of[User](), model.Of[Post](), model.Of[Comment]()}
	})
	var posts []Post
	err := h.run(func(ctx context.Context) (err error) {
		posts, err = model.Query[Post]().Where(db.Eq("published", true), db.GT("votes", 100)).OrderBy("id").Get(ctx)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	want := `SELECT "id", "user_id", "title", "published", "votes", "created_at", "updated_at" FROM "posts" WHERE "published" = $1 AND "votes" > $2 ORDER BY "id"`
	if s := rec.statements(); len(s) != 1 || s[0] != want {
		t.Fatalf("SQL = %q", s)
	}
	if len(posts) != 2 || posts[1].Title != "b" || posts[0].User != nil || posts[0].Comments != nil {
		t.Fatalf("posts = %+v", posts)
	}
}

func TestModelColumnErrors(t *testing.T) { // DB-021, DB-022
	rec := &recorder{}
	h := newHarness(t, rec, nil)
	dynamic := strings.ToLower("TITEL")
	for name, run := range map[string]func(ctx context.Context) error{
		"constant": func(ctx context.Context) error {
			_, err := model.Query[Post]().Where(db.Eq("titel", "title")).Get(ctx)
			return err
		},
		"dynamic": func(ctx context.Context) error {
			_, err := model.Query[Post]().OrderBy(dynamic).First(ctx)
			return err
		},
		"nested": func(ctx context.Context) error {
			_, err := model.Query[Post]().Where(db.Or(db.Eq("title", "x"), db.Not(db.IsNull("titel")))).Count(ctx)
			return err
		},
		"update key": func(ctx context.Context) error {
			p := Post{ID: 1}
			return model.Update(ctx, &p, db.Values{"titel": "x"})
		},
	} {
		err := h.run(run)
		if !errors.Is(err, db.ErrUnknownColumn) || !strings.Contains(err.Error(), `db: Post: `) || !strings.Contains(err.Error(), `did you mean "title"?`) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
	if s := rec.statements(); len(s) != 0 {
		t.Fatalf("statements = %q", s)
	}
}

type Dup struct {
	ID    int64
	Title string
	Other string `db:"title"`
}

func TestInvalidModelAtFirstUse(t *testing.T) { // DB-023
	rec := &recorder{}
	h := newHarness(t, rec, nil)
	err := h.run(func(ctx context.Context) error {
		_, err := model.Query[Dup]().Where(db.Eq("id", 1)).Get(ctx)
		return err
	})
	if !errors.Is(err, db.ErrInvalidModel) || !strings.Contains(err.Error(), `duplicate column "title"`) || len(rec.statements()) != 0 {
		t.Fatalf("err = %v", err)
	}
	if err := h.run(func(ctx context.Context) error { _, err := model.Query[*Post]().Get(ctx); return err }); !errors.Is(err, db.ErrInvalidModel) {
		t.Fatalf("pointer model = %v", err)
	}
}

type Orphan struct {
	ID   int64
	User *User `model:"belongs_to"`
}

func TestRegisteredModelFailsStartupOffline(t *testing.T) { // DB-024
	rec := &recorder{}
	_, err := newApp(nil, func(c *db.Config) { c.Models = []db.Model{model.Of[Orphan]()} })
	if err == nil || !strings.Contains(err.Error(), `Orphan.User: Orphan has no column "user_id"`) {
		t.Fatalf("New = %v", err)
	}
	if rec.conns != 0 {
		t.Fatal("connected")
	}
	// Valid models register without a URL: the module stays dormant.
	if _, err := newApp(nil, func(c *db.Config) { c.Models = []db.Model{model.Of[Post](), model.Of[User]()} }); err != nil {
		t.Fatal(err)
	}
}

func TestFind(t *testing.T) {
	rec := postsRecorder(postRow(7, "x"))
	h := newHarness(t, rec, nil)
	var p Post
	if err := h.run(func(ctx context.Context) (err error) { p, err = model.Find[Post](ctx, 7); return err }); err != nil || p.ID != 7 {
		t.Fatal(p, err)
	}
	if s, args := rec.statements()[0], rec.lastArgs(); !strings.HasSuffix(s, `FROM "posts" WHERE "id" = $1 LIMIT $2`) || !reflect.DeepEqual(args, []any{int64(7), int64(1)}) {
		t.Fatalf("SQL %q args %v", s, args)
	}
	empty := postsRecorder()
	h2 := newHarness(t, empty, nil)
	if err := h2.run(func(ctx context.Context) error { _, err := model.Find[Post](ctx, int64(9)); return err }); !errors.Is(err, db.ErrNotFound) {
		t.Fatalf("missing = %v", err)
	}
	for _, id := range []any{"7", uint64(1 << 63), 0} {
		err := h2.run(func(ctx context.Context) error { _, err := model.Find[Post](ctx, id); return err })
		if !errors.Is(err, db.ErrInvalidQuery) {
			t.Errorf("Find(%v) = %v", id, err)
		}
	}
}

func TestCreateAndUpdate(t *testing.T) {
	var lastSQL string
	rec := &recorder{query: func(q string, args []driver.Value) ([]string, [][]driver.Value, error) {
		lastSQL = q
		return postCols, [][]driver.Value{postRow(42, "returned")}, nil
	}}
	h := newHarness(t, rec, nil)
	p := Post{UserID: 1, Title: "hello"}
	if err := h.run(func(ctx context.Context) error { return model.Create(ctx, &p) }); err != nil {
		t.Fatal(err)
	}
	want := `INSERT INTO "posts" ("created_at", "published", "title", "updated_at", "user_id", "votes") VALUES ($1, $2, $3, $4, $5, $6) RETURNING "id", "user_id", "title", "published", "votes", "created_at", "updated_at"`
	if lastSQL != want || p.ID != 42 || p.Title != "returned" {
		t.Fatalf("SQL %q\npost %+v", lastSQL, p)
	}
	if args := rec.lastArgs(); args[0] != args[3] || args[0].(time.Time).IsZero() {
		t.Fatalf("timestamps = %v", args)
	}

	if err := h.run(func(ctx context.Context) error { return model.Update(ctx, &p, db.Values{"title": "new"}) }); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(lastSQL, `UPDATE "posts" SET "title" = $1, "updated_at" = $2 WHERE "id" = $3 RETURNING "id"`) {
		t.Fatalf("SQL %q", lastSQL)
	}
	for _, vals := range []db.Values{{"id": 3}, {"created_at": time.Now()}, {}} {
		if err := h.run(func(ctx context.Context) error { return model.Update(ctx, &p, vals) }); !errors.Is(err, db.ErrInvalidQuery) {
			t.Errorf("Update(%v) = %v", vals, err)
		}
	}
	zero := Post{}
	if err := h.run(func(ctx context.Context) error { return model.Update(ctx, &zero, db.Values{"title": "x"}) }); !errors.Is(err, db.ErrInvalidQuery) {
		t.Fatalf("zero key = %v", err)
	}
}

func TestUpdateMissingRow(t *testing.T) {
	h := newHarness(t, postsRecorder(), nil)
	p := Post{ID: 5, Title: "keep"}
	err := h.run(func(ctx context.Context) error { return model.Update(ctx, &p, db.Values{"title": "x"}) })
	if !errors.Is(err, db.ErrNotFound) || p.Title != "keep" {
		t.Fatalf("err %v post %+v", err, p)
	}
}

func TestModelWriteRolledBack(t *testing.T) {
	rec := postsRecorder(postRow(1, "a"))
	h := newHarness(t, rec, nil)
	fail := errors.New("second step failed")
	err := h.run(func(ctx context.Context) error {
		return db.Transaction(ctx, func(ctx context.Context) error {
			p := Post{UserID: 1, Title: "a"}
			if err := model.Create(ctx, &p); err != nil {
				return err
			}
			if _, err := model.Query[Post]().Where(db.Eq("title", "a")).Get(ctx); err != nil {
				return err
			}
			return fail
		})
	})
	s := rec.statements()
	if !errors.Is(err, fail) || len(s) != 4 || s[0] != "BEGIN" || s[3] != "ROLLBACK" {
		t.Fatalf("err %v statements %q", err, s)
	}
}

type PostMissing struct{ core.NotFound[PostMissing] }

type PostView struct {
	ID    int64  `json:"id"`
	Title string `json:"title"`
}

type FindInput struct {
	ID int64 `json:"id"`
}

func FindPost(ctx context.Context, in FindInput) (PostView, core.Err[PostMissing]) {
	post, err := model.Find[Post](ctx, in.ID)
	if errors.Is(err, db.ErrNotFound) {
		return PostView{}, PostMissing{}
	}
	if err != nil {
		return PostView{}, err
	}
	return PostView{ID: post.ID, Title: post.Title}, nil
}

func TestSameCommandAcrossChannels(t *testing.T) {
	rows := [][]driver.Value{postRow(3, "found")}
	rec := &recorder{query: func(_ string, args []driver.Value) ([]string, [][]driver.Value, error) {
		if args[0] == int64(404) {
			return postCols, nil, nil
		}
		if args[0] == int64(500) {
			return nil, nil, errors.New("connection refused to 10.0.0.1 password=hunter2")
		}
		return postCols, rows, nil
	}}
	var cmd *core.Command[FindInput, PostView]
	c := origotest.New(t, origo.Options[core.App]{
		Env: origo.NewEnv(map[string]string{"DATABASE_URL": "fake://h/d"}),
		Config: origo.Config{
			Channels: []core.Channel{web.New(web.Config{}), cli.New(cli.Config{}), mcp.New(mcp.Config{Path: "/mcp"})},
		},
		Configure: func(cfg *origo.Config, _ *origo.Env) {
			origo.Section[db.Config](cfg).Drivers = []db.Driver{fakeDriver(rec)}
		},
		Register: func(a *core.App) {
			cmd = a.HTTP("GET /posts/{id}").CLI("post").MCP("find_post").Command(FindPost)
		},
	})
	origotest.Parity(t, c, cmd, FindInput{ID: 3})
	origotest.Parity(t, c, cmd, FindInput{ID: 404})
	r := c.HTTP("GET /posts/404").Status(404)
	_ = r
	body := c.HTTP("GET /posts/500").Status(500)
	var problem map[string]any
	body.Decode(&problem)
	for _, v := range problem {
		if s, ok := v.(string); ok && (strings.Contains(s, "hunter2") || strings.Contains(s, "10.0.0.1")) {
			t.Fatalf("driver detail leaked: %v", problem)
		}
	}
}

func TestTimestampsFollowTheAppClock(t *testing.T) {
	frozen := time.Date(2026, 12, 31, 23, 59, 0, 0, time.UTC)
	fixed := time.Date(2001, 1, 1, 0, 0, 0, 0, time.UTC)
	for name, tc := range map[string]struct {
		configure func(*db.Config)
		want      time.Time
	}{
		"app clock": {nil, frozen},
		// An explicit db.Config.Now wins over the app's clock.
		"config now": {func(c *db.Config) { c.Now = func() time.Time { return fixed } }, fixed},
	} {
		t.Run(name, func(t *testing.T) {
			rec := &recorder{query: func(string, []driver.Value) ([]string, [][]driver.Value, error) {
				return postCols, [][]driver.Value{postRow(42, "returned")}, nil
			}}
			h := newHarnessWith(t, rec, origo.Config{Clock: func() time.Time { return frozen }}, tc.configure)
			p := Post{UserID: 1, Title: "hello"}
			if err := h.run(func(ctx context.Context) error { return model.Create(ctx, &p) }); err != nil {
				t.Fatal(err)
			}
			if args := rec.lastArgs(); !args[0].(time.Time).Equal(tc.want) || !args[3].(time.Time).Equal(tc.want) {
				t.Fatalf("timestamps = %v, want %v", args, tc.want)
			}
		})
	}
}
