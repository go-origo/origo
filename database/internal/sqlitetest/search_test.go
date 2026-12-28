package sqlitetest

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/cli"
	"github.com/go-origo/origo/core"
	db "github.com/go-origo/origo/database"
	"github.com/go-origo/origo/database/dbtest"
	"github.com/go-origo/origo/database/model"
	"github.com/go-origo/origo/database/schema"
	"github.com/go-origo/origo/database/search"
	"github.com/go-origo/origo/database/search/meilisearch"
	"github.com/go-origo/origo/database/search/searchtest"
	origotest "github.com/go-origo/origo/testing"
	"github.com/go-origo/origo/web"
)

type Writer struct {
	ID   int64
	Name string
}

type Article struct {
	ID        int64
	Title     string    `search:"text,weight=3"`
	Body      string    `search:"text"`
	SKU       string    `db:"sku" search:"prefix"`
	WriterID  int64     `search:"filterable"`
	Likes     *int64    `search:"filterable,sortable"`
	PostedAt  time.Time `search:"filterable,sortable"`
	Views     int64
	DeletedAt model.DeletedAt
	Writer    *Writer `model:"belongs_to"`
}

// Page is limited by SearchIndexed.
type Page struct {
	ID        string
	Name      string `search:"text"`
	Published bool
}

func (Page) SearchIndexed(q model.Builder[Page]) model.Builder[Page] {
	return q.Where(db.Eq("published", true))
}

type searchShop struct {
	core.Core[searchShop]
	search.Console[searchShop]
}

type SearchInput struct {
	Q      string `json:"q"`
	Writer int64  `json:"author"`
	Page   int    `json:"page"`
}

// Search is the command of the package documentation.
func Search(ctx context.Context, in SearchInput) (db.Paginator[Article], core.NoErrors) {
	posts, err := search.Query[Article](in.Q).
		Where(db.Eq("writer_id", in.Writer)).
		With("writer").
		Paginate(ctx, db.Page(in.Page, 2))
	return posts, err
}

type searchApp struct {
	*origotest.Client
	db *dbtest.DB
}

func (a searchApp) run(t *testing.T, fn func(ctx context.Context) error) {
	t.Helper()
	if err := a.db.Run(fn); err != nil {
		t.Fatal(err)
	}
}

func create(ctx context.Context, table string) error {
	_, err := db.Exec(ctx, table)
	return err
}

// newSearch starts an app with the tables of the models. engine nil keeps the
// engine of env.
func newSearch(t *testing.T, target target, env map[string]string, engine search.Engine, configure ...func(*origo.Config)) searchApp {
	t.Helper()
	env = maps.Clone(env)
	if env == nil {
		env = map[string]string{}
	}
	env["DATABASE_URL"] = target.url
	opts, d := dbtest.Isolate(t, origo.Options[searchShop]{
		Env:    origo.NewEnv(env),
		Config: origo.Config{HTTP: &web.Config{}, CLI: &cli.Config{Name: "shop"}},
		Configure: func(cfg *origo.Config, _ *origo.Env) {
			c := origo.Section[db.Config](cfg)
			c.Drivers = []db.Driver{target.driver}
			c.Models = []db.Model{model.Of[Writer](), model.Of[Article](), model.Of[Page]()}
			s := origo.Section[search.Config](cfg)
			s.Models = []search.Model{search.Of[Article](), search.Of[Page]()}
			s.Drivers = []search.Driver{meilisearch.Driver}
			s.Engine = engine
			for _, f := range configure {
				f(cfg)
			}
		},
		Routes: func(a *searchShop) { a.HTTP("GET /posts").Command(Search) },
	})
	app := searchApp{origotest.New(t, opts), d}
	app.run(t, func(ctx context.Context) error {
		return errors.Join(
			schema.Create(ctx, "writers", func(t *schema.Blueprint) { t.ID(); t.String("name", 100) }),
			schema.Create(ctx, "articles", func(t *schema.Blueprint) {
				t.ID()
				t.Text("title")
				t.Text("body")
				t.Text("sku")
				t.BigInteger("writer_id")
				t.BigInteger("likes").Nullable()
				t.Timestamp("posted_at")
				t.BigInteger("views").Default(0)
				t.SoftDeletes()
			}),
			create(ctx, "CREATE TABLE pages (id text PRIMARY KEY, name text NOT NULL, published boolean NOT NULL)"),
		)
	})
	return app
}

var posted = time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)

func seed(ctx context.Context) error {
	if err := model.CreateMany(ctx, []Writer{{Name: "Ann"}, {Name: "Bob"}}); err != nil {
		return err
	}
	likes := func(n int64) *int64 { return &n }
	return model.CreateMany(ctx, []Article{
		{Title: "Green mountain tea", Body: "Brewed slowly", SKU: "TEA_1", WriterID: 1, Likes: likes(5), PostedAt: posted},
		{Title: "Black coffee", Body: "From the mountain", SKU: "COF_1", WriterID: 1, Likes: likes(9), PostedAt: posted.Add(time.Hour)},
		{Title: "Bicycle", Body: "For every Mountain", SKU: "BIC%1", WriterID: 2, PostedAt: posted.Add(2 * time.Hour)},
		{Title: "Offer", Body: "Now 100% off", SKU: "xTEA_1", WriterID: 1, Likes: likes(5), PostedAt: posted.Add(3 * time.Hour)},
	})
}

func ids(posts []Article) []int64 {
	out := []int64{}
	for _, p := range posts {
		out = append(out, p.ID)
	}
	return out
}

// engines are what the same searches run on. Each call starts empty.
func engines(t *testing.T) map[string]func(t *testing.T) (map[string]string, search.Engine) {
	all := map[string]func(t *testing.T) (map[string]string, search.Engine){
		"database": func(*testing.T) (map[string]string, search.Engine) { return nil, nil },
		"fake":     func(*testing.T) (map[string]string, search.Engine) { return nil, searchtest.New() },
	}
	if url := os.Getenv("ORIGO_TEST_MEILISEARCH_URL"); url != "" {
		all["meilisearch"] = func(t *testing.T) (map[string]string, search.Engine) {
			return map[string]string{"SEARCH_DRIVER": "meilisearch", "SEARCH_URL": url, "SEARCH_PREFIX": fmt.Sprintf("origo_test_%d_", time.Now().UnixNano())}, nil
		}
	}
	return all
}

func TestSearch(t *testing.T) {
	for name, target := range sessionTargets(t) {
		for engine, open := range engines(t) {
			t.Run(name+"/"+engine, func(t *testing.T) {
				env, e := open(t)
				app := newSearch(t, target, env, e)
				app.CLI("search:index").OK()
				t.Cleanup(func() {
					app.CLIContext(context.Background(), "search:delete-index", "articles").OK()
					app.CLIContext(context.Background(), "search:delete-index", "Page").OK()
				})
				app.run(t, seed)
				// Meilisearch indexes the writes in the background; an import waits.
				app.CLI("search:import", "articles").OK()
				app.run(t, func(ctx context.Context) error { searches(ctx, t); return nil })

				var page db.Paginator[Article]
				app.HTTP("GET /posts?q=mountain&author=1&page=1").OK().Decode(&page)
				if got := ids(page.Data); len(got) != 2 || page.Total != 2 || page.LastPage != 1 || page.Data[0].Writer == nil || page.Data[0].Writer.Name != "Ann" {
					t.Errorf("GET /posts = %+v", page)
				}
				app.HTTP("GET /posts?q=&author=1&page=2").OK().Decode(&page)
				if len(page.Data) != 1 || page.Total != 3 || page.LastPage != 2 || page.CurrentPage != 2 {
					t.Errorf("GET /posts, page 2 = %+v", page)
				}
			})
		}
	}
}

func searches(ctx context.Context, t *testing.T) {
	for _, tt := range []struct {
		name string
		b    search.Builder[Article]
		want []int64
	}{
		{"any text field", search.Query[Article]("MOUNTAIN"), []int64{1, 2, 3}},
		{"nothing", search.Query[Article]("zeppelin"), []int64{}},
		{"filter", search.Query[Article]("mountain").Where(db.Eq("writer_id", 1)), []int64{1, 2}},
		{"list", search.Query[Article]("").Where(db.In("likes", 9, 10)), []int64{2}},
		{"range and null", search.Query[Article]("").Where(db.And(db.Between("likes", 5, 8), db.NotNull("likes"))), []int64{1, 4}},
		{"null", search.Query[Article]("").Where(db.IsNull("likes")), []int64{3}},
		{"time", search.Query[Article]("").Where(db.GT("posted_at", posted.Add(time.Hour))), []int64{3, 4}},
		{"key", search.Query[Article]("").Where(db.NotIn("id", int64(1), int64(2))), []int64{3, 4}},
		{"blank", search.Query[Article](" \x00\t"), []int64{1, 2, 3, 4}},
	} {
		got, err := tt.b.Get(ctx)
		if g := slices.Sorted(slices.Values(ids(got))); err != nil || !slices.Equal(g, tt.want) {
			t.Errorf("%s: found %v, %v, want %v", tt.name, g, err, tt.want)
		}
	}
	for _, tt := range []struct {
		name string
		b    search.Builder[Article]
		want []int64
	}{
		{"by time", search.Query[Article]("mountain").OrderByDesc("posted_at"), []int64{3, 2, 1}},
		{"ties by the newest key", search.Query[Article]("").Where(db.NotNull("likes")).OrderBy("likes"), []int64{4, 1, 2}},
		{"by key", search.Query[Article]("").OrderBy("id").Limit(2), []int64{1, 2}},
	} {
		got, err := tt.b.Get(ctx)
		if err != nil || !slices.Equal(ids(got), tt.want) {
			t.Errorf("%s: found %v, %v, want %v", tt.name, ids(got), err, tt.want)
		}
	}
	keys, err := search.Query[Article]("mountain").OrderBy("id").Keys(ctx)
	if err != nil || !slices.Equal(keys, []any{int64(1), int64(2), int64(3)}) {
		t.Errorf("Keys = %#v, %v", keys, err)
	}
	first, err := search.Query[Article]("coffee").With("writer").First(ctx)
	if err != nil || first.ID != 2 || first.Writer == nil {
		t.Errorf("First = %+v, %v", first, err)
	}
	if _, err := search.Query[Article]("zeppelin").First(ctx); !errors.Is(err, db.ErrNotFound) {
		t.Errorf("First without a match: %v", err)
	}
	for name, b := range map[string]search.Builder[Article]{
		"untagged filter":    search.Query[Article]("").Where(db.Eq("views", 1)),
		"text filter":        search.Query[Article]("").Where(db.Eq("title", "x")),
		"unknown column":     search.Query[Article]("").Where(db.Eq("nope", 1)),
		"untagged order":     search.Query[Article]("").OrderBy("writer_id"),
		"or":                 search.Query[Article]("").Where(db.Or(db.Eq("writer_id", 1), db.Eq("writer_id", 2))),
		"like":               search.Query[Article]("").Where(db.Like("writer_id", "1%")),
		"limit":              search.Query[Article]("").Limit(0),
		"filter after order": search.Query[Article]("").OrderBy("likes").Where(db.Cond(db.Raw("1 = 1"))),
	} {
		if _, err := b.Get(ctx); !errors.Is(err, search.ErrInvalidQuery) {
			t.Errorf("%s: %v, want ErrInvalidQuery", name, err)
		}
	}
	if _, err := search.Query[Article]("").Where(db.Eq("likes", nil)).Get(ctx); err == nil {
		t.Error("a nil value was accepted")
	}
	if _, err := search.Query[Writer]("").Get(ctx); !errors.Is(err, search.ErrInvalidQuery) || !strings.Contains(err.Error(), "search.Of[sqlitetest.Writer]()") {
		t.Errorf("a model that is not searchable: %v", err)
	}
}

// The database engine matches % and _ as themselves, a prefix field by its start,
// and the terms as one text, alike on SQLite and PostgreSQL.
func TestSearchDatabaseEngine(t *testing.T) {
	for name, target := range sessionTargets(t) {
		t.Run(name, func(t *testing.T) {
			app := newSearch(t, target, nil, nil)
			app.run(t, seed)
			app.run(t, func(ctx context.Context) error {
				for terms, want := range map[string][]int64{
					"mountain":     {3, 2, 1},
					"tea_1":        {1},
					"TEA_":         {1},
					"tea%":         {},
					"tea1":         {},
					"bic%1":        {3},
					"100%":         {4},
					"%":            {4},
					"_":            {},
					"!":            {},
					"mountain tea": {1},
					"tea mountain": {},
					"' OR 1=1 --":  {},
				} {
					got, err := search.Query[Article](terms).Get(ctx)
					if err != nil || !slices.Equal(ids(got), want) {
						t.Errorf("%q: found %v, %v, want %v", terms, ids(got), err, want)
					}
				}
				return nil
			})
			for _, args := range [][]string{{"search:index"}, {"search:import", "Article", "--fresh"}, {"search:flush", "sqlitetest.Article"}, {"search:delete-index", "articles"}} {
				if out := app.CLI(args...).OK(); !strings.Contains(string(out.Body), "skipped") {
					t.Errorf("%v printed %s", args, out.Body)
				}
			}
		})
	}
}

// Each write of a model updates the index after its commit.
func TestSearchKeepsTheIndex(t *testing.T) {
	for name, target := range sessionTargets(t) {
		t.Run(name, func(t *testing.T) {
			found := searchtest.New()
			app := newSearch(t, target, nil, found)
			app.run(t, seed)
			searchtest.AssertIndexed[Article](t, found, 1, 2, 3, 4)
			terms := func(ctx context.Context, terms string, want ...any) {
				t.Helper()
				if keys, err := search.Query[Article](terms).OrderBy("id").Keys(ctx); err != nil || !slices.Equal(keys, want) {
					t.Errorf("%q: the index holds %v, %v, want %v", terms, keys, err, want)
				}
			}
			errRollback := errors.New("roll back")
			app.run(t, func(ctx context.Context) error {
				post, err := model.Find[Article](ctx, int64(1))
				if err != nil {
					return err
				}
				err = db.Transaction(ctx, func(ctx context.Context) error {
					if err := errors.Join(
						model.Update(ctx, &post, db.Values{"title": "White tea"}),
						model.Create(ctx, &Article{Title: "Ghost", PostedAt: posted}),
						search.Sync(ctx, model.Query[Article]()),
					); err != nil {
						return err
					}
					terms(ctx, "white")
					return errRollback
				})
				if !errors.Is(err, errRollback) {
					return err
				}
				terms(ctx, "white")
				terms(ctx, "ghost")

				if post, err = model.Find[Article](ctx, int64(1)); err != nil {
					return err
				}
				if err := db.Transaction(ctx, func(ctx context.Context) error {
					return model.Update(ctx, &post, db.Values{"title": "White tea"})
				}); err != nil {
					return err
				}
				terms(ctx, "white", int64(1))
				post.Title = "Red tea"
				if err := model.Save(ctx, &post); err != nil {
					return err
				}
				terms(ctx, "white")
				terms(ctx, "red", int64(1))
				if err := model.Delete(ctx, &post); err != nil {
					return err
				}
				searchtest.AssertNotIndexed[Article](t, found, 1)
				if err := model.Restore(ctx, &post); err != nil {
					return err
				}
				searchtest.AssertIndexed[Article](t, found, 1)

				// A bulk write needs Sync.
				tea := model.Query[Article]().Where(db.Eq("writer_id", 1))
				if _, err := tea.Update(ctx, db.Values{"title": "Bulk"}); err != nil {
					return err
				}
				terms(ctx, "bulk")
				if err := search.Sync(ctx, tea); err != nil {
					return err
				}
				terms(ctx, "bulk", int64(1), int64(2), int64(4))
				gone, err := tea.Get(ctx)
				if err != nil {
					return err
				}
				if _, err := tea.ForceDelete(ctx); err != nil {
					return err
				}
				// The index is behind, but a search does not show the rows.
				terms(ctx, "bulk", int64(1), int64(2), int64(4))
				if got, err := search.Query[Article]("bulk").Get(ctx); err != nil || len(got) != 0 {
					t.Errorf("found deleted rows: %v, %v", got, err)
				}
				if err := errors.Join(search.Sync(ctx, gone[:2]), search.Sync(ctx, gone[2]), search.Sync(ctx, &gone[2])); err != nil {
					return err
				}
				terms(ctx, "bulk")
				if err := search.Sync(ctx, Writer{}); !errors.Is(err, search.ErrInvalidQuery) {
					t.Errorf("Sync of a model that is not searchable: %v", err)
				}
				return search.Sync(ctx, []Article{})
			})
		})
	}
}

func TestSearchIndexed(t *testing.T) {
	for name, target := range sessionTargets(t) {
		for engine, e := range map[string]search.Engine{"database": nil, "fake": searchtest.New()} {
			t.Run(name+"/"+engine, func(t *testing.T) {
				app := newSearch(t, target, nil, e)
				app.run(t, func(ctx context.Context) error {
					draft := Page{ID: "a-1", Name: "Draft page"}
					if err := errors.Join(model.Create(ctx, &draft), model.Create(ctx, &Page{ID: "b-2", Name: "Public page", Published: true})); err != nil {
						return err
					}
					found := func(want ...any) {
						t.Helper()
						if keys, err := search.Query[Page]("page").Keys(ctx); err != nil || !slices.Equal(keys, want) {
							t.Errorf("found %v, %v, want %v", keys, err, want)
						}
					}
					found("b-2")
					// published has no tag, but SearchIndexed reads it.
					if err := model.Update(ctx, &draft, db.Values{"published": true}); err != nil {
						return err
					}
					found("b-2", "a-1")
					if err := model.Update(ctx, &draft, db.Values{"published": false}); err != nil {
						return err
					}
					found("b-2")
					return nil
				})
			})
		}
	}
}

// overtaken holds the first document titled First until another change of the row
// reaches the engine, or 200ms.
type overtaken struct {
	*searchtest.Fake
	first, second chan struct{}
}

func (e overtaken) Upsert(ctx context.Context, ix *search.Index, docs []search.Document) error {
	if docs[0].Values["title"] == "First" {
		close(e.first)
		select {
		case <-e.second:
		case <-time.After(200 * time.Millisecond):
		}
		return e.Fake.Upsert(ctx, ix, docs)
	}
	err := e.Fake.Upsert(ctx, ix, docs)
	if docs[0].Values["title"] == "Second" {
		close(e.second)
	}
	return err
}

// The last of concurrent writes of a row is the one in the index, whichever
// reaches the engine first.
func TestSearchConcurrentSaves(t *testing.T) {
	for name, target := range sessionTargets(t) {
		t.Run(name, func(t *testing.T) {
			e := overtaken{searchtest.New(), make(chan struct{}), make(chan struct{})}
			app := newSearch(t, target, nil, e)
			app.run(t, seed)
			app.run(t, func(ctx context.Context) error {
				update := func(title string) error {
					return model.Update(ctx, &Article{ID: 1}, db.Values{"title": title})
				}
				var wg sync.WaitGroup
				wg.Go(func() {
					if err := update("First"); err != nil {
						t.Error(err)
					}
				})
				<-e.first
				if err := update("Second"); err != nil {
					return err
				}
				wg.Wait()
				if keys, err := search.Query[Article]("second").Keys(ctx); err != nil || !slices.Equal(keys, []any{int64(1)}) {
					t.Errorf("the index holds %v, %v for the last title", keys, err)
				}
				return nil
			})
		})
	}
}

// broken fails every change and counts the documents of each Upsert.
type broken struct {
	search.Engine
	err    error
	chunks []int
}

func (b *broken) Upsert(ctx context.Context, ix *search.Index, docs []search.Document) error {
	b.chunks = append(b.chunks, len(docs))
	if b.err != nil {
		return b.err
	}
	return b.Engine.Upsert(ctx, ix, docs)
}

func (b *broken) Search(ctx context.Context, ix *search.Index, r search.Request) (search.Hits, error) {
	if b.err != nil {
		return search.Hits{}, b.err
	}
	return b.Engine.Search(ctx, ix, r)
}

func TestSearchEngineFailure(t *testing.T) {
	var log bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&log, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })
	for name, target := range sessionTargets(t) {
		t.Run(name, func(t *testing.T) {
			log.Reset()
			e := &broken{Engine: searchtest.New(), err: fmt.Errorf("engine: %w: connection refused", search.ErrUnavailable)}
			var reported []error
			app := newSearch(t, target, nil, e, func(cfg *origo.Config) {
				cfg.Errors.Report = func(_ context.Context, err error) { reported = append(reported, err) }
			})
			post := Article{Title: "Private title", PostedAt: posted}
			app.run(t, func(ctx context.Context) error {
				if err := model.Create(ctx, &post); err != nil {
					t.Errorf("the engine failed the write: %v", err)
				}
				if err := db.Transaction(ctx, func(ctx context.Context) error { return model.Save(ctx, &post) }); err != nil {
					t.Errorf("the engine failed the transaction: %v", err)
				}
				if err := search.Sync(ctx, post); !errors.Is(err, search.ErrUnavailable) {
					t.Errorf("Sync = %v", err)
				}
				return nil
			})
			if out := log.String(); strings.Count(out, "search.Sync") != 2 || strings.Count(out, fmt.Sprintf("index=articles key=%d ", post.ID)) != 2 || strings.Contains(out, "Private") {
				t.Errorf("logged %s", out)
			}
			if len(reported) != 2 || !errors.Is(reported[0], search.ErrUnavailable) {
				t.Errorf("reported %v, want the error of each write once", reported)
			}
			app.HTTP("GET /posts?q=tea&author=1&page=1").Status(503).Code("search_unavailable")
			if out := app.CLI("search:import", "articles"); out.Err == nil || !strings.Contains(out.Err.Error(), "connection refused") {
				t.Errorf("search:import: %v", out.Err)
			}
		})
	}
}

// hanging never answers in time, and keeps the deadline of each Upsert.
type hanging struct {
	search.Engine
	deadlines []time.Time
}

func (h *hanging) Upsert(ctx context.Context, _ *search.Index, _ []search.Document) error {
	deadline, _ := ctx.Deadline()
	h.deadlines = append(h.deadlines, deadline)
	return errors.Join(context.DeadlineExceeded, ctx.Err())
}

// A CreateMany, and all the writes of a transaction, share one deadline for the
// index, which the end of the caller does not cut short.
func TestSearchHangingEngine(t *testing.T) {
	old := slog.Default()
	slog.SetDefault(slog.New(slog.DiscardHandler))
	t.Cleanup(func() { slog.SetDefault(old) })
	for name, target := range sessionTargets(t) {
		t.Run(name, func(t *testing.T) {
			e := &hanging{Engine: searchtest.New()}
			app := newSearch(t, target, nil, e)
			many := func(ctx context.Context) error {
				return model.CreateMany(ctx, []Article{{Title: "One", PostedAt: posted}, {Title: "Two", PostedAt: posted}, {Title: "Three", PostedAt: posted}})
			}
			app.run(t, func(ctx context.Context) error {
				for what, write := range map[string]func(ctx context.Context) error{
					"CreateMany": many,
					"transaction": func(ctx context.Context) error {
						return db.Transaction(ctx, func(ctx context.Context) error {
							return errors.Join(many(ctx), model.Create(ctx, &Article{Title: "Four", PostedAt: posted}))
						})
					},
				} {
					e.deadlines = nil
					ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
					callers, _ := ctx.Deadline()
					err := write(ctx)
					cancel()
					if err != nil {
						return err
					}
					if len(e.deadlines) < 3 || !e.deadlines[0].After(callers) || time.Until(e.deadlines[0]) > 30*time.Second {
						t.Fatalf("%s: the deadlines of the engine are %v, that of the caller %v", what, e.deadlines, callers)
					}
					if slices.ContainsFunc(e.deadlines, func(d time.Time) bool { return !d.Equal(e.deadlines[0]) }) {
						t.Errorf("%s: each row has its own deadline: %v", what, e.deadlines)
					}
				}
				return nil
			})
		})
	}
}

// An import reads and sends a table in chunks.
func TestSearchImport(t *testing.T) {
	for name, target := range sessionTargets(t) {
		t.Run(name, func(t *testing.T) {
			e := &broken{Engine: searchtest.New()}
			app := newSearch(t, target, nil, e)
			const rows = 2300
			app.run(t, func(ctx context.Context) error {
				insert := "INSERT INTO articles (title, body, sku, writer_id, posted_at) VALUES (?, '', '', 1, ?)"
				if d, err := db.DialectOf(ctx); err != nil {
					return err
				} else if d == db.Postgres {
					insert = "INSERT INTO articles (title, body, sku, writer_id, posted_at) VALUES ($1, '', '', 1, $2)"
				}
				return db.Transaction(ctx, func(ctx context.Context) error {
					for i := range rows {
						if _, err := db.Exec(ctx, insert, fmt.Sprintf("Article %d", i), posted); err != nil {
							return err
						}
					}
					return nil
				})
			})
			app.CLI("search:import", "articles").OK()
			if want := []int{500, 500, 500, 500, 300}; !slices.Equal(e.chunks, want) {
				t.Errorf("sent chunks of %v, want %v", e.chunks, want)
			}
			app.run(t, func(ctx context.Context) error {
				got, err := search.Query[Article]("article").Get(ctx)
				if err != nil || len(got) != 1000 {
					t.Errorf("Get without a limit found %d, %v, want 1000", len(got), err)
				}
				if got, err = search.Query[Article]("article").Limit(2000).OrderBy("id").Get(ctx); err != nil || len(got) != 2000 || got[1999].ID != 2000 {
					t.Errorf("Limit(2000) found %d, %v", len(got), err)
				}
				// The rows go, and only a fresh import forgets them.
				_, err = model.Query[Article]().Where(db.GT("id", 10)).ForceDelete(ctx)
				return err
			})
			app.CLI("search:import", "models.Post").Category(core.CategoryNotFound)
			app.CLI("search:import", "articles").OK()
			f := e.Engine.(*searchtest.Fake)
			searchtest.AssertIndexed[Article](t, f, 1, 10, 11)
			app.CLI("search:import", "articles", "--fresh").OK()
			searchtest.AssertIndexed[Article](t, f, 1, 10)
			searchtest.AssertNotIndexed[Article](t, f, 11)
			app.CLI("search:flush", "Article").OK()
			searchtest.AssertNotIndexed[Article](t, f, 1)
		})
	}
}
