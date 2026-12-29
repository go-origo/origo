// Package dbsuite is the integration suite of origo/database that every
// driver module runs on its database: raw SQL, the table builder, models,
// relationships, pagination, transactions, events, factories and dbtest.
// Tests whose SQL only one dialect speaks stay in the driver module.
package dbsuite

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/core"
	db "github.com/go-origo/origo/database"
	"github.com/go-origo/origo/database/dbtest"
	"github.com/go-origo/origo/database/model"
	"github.com/go-origo/origo/database/schema"
)

// Target is the database the suite runs on.
type Target struct {
	// Driver is the driver under test.
	Driver db.Driver
	// URL is a disposable database; dbtest.Isolate gives each test its own
	// part of it.
	URL string
	// SlowSQL is a query that runs for seconds, to cancel.
	SlowSQL string
}

// Run runs the suite on tg.
func Run(t *testing.T, tg Target) {
	for name, test := range map[string]func(*testing.T, Target){
		"PingRawAndModel":           testPingRawAndModel,
		"ConflictAndCancellation":   testConflictAndCancellation,
		"TransactionRollbackEvents": testTransactionRollbackAndEvents,
		"Savepoints":                testSavepoints,
		"ModelRelations":            testModelRelations,
		"SoftDeleteHooksAndWrites":  testSoftDeleteHooksAndWrites,
		"PaginationAndIterators":    testPaginationAndIterators,
		"TableBuilderAdvanced":      testTableBuilderAdvanced,
		"ConsumerThreeLevels":       testConsumerThreeLevels,
		"ConsumerBranchesAndReport": testConsumerBranchesAndReport,
		"ConsumerRawFragments":      testConsumerRawFragments,
		"SelfRelationReviewedSQL":   testSelfRelationAndReviewedSQL,
		"FactoryGraphQueryCounts":   testFactoryGraphAndQueryCounts,
		"IsolatedAppsInParallel":    testIsolatedAppsInParallel,
		"LocksOffsetsAndLike":       testLocksOffsetsAndLike,
		"ConstraintStates":          testConstraintStates,
		"SchemaTypes":               testSchemaTypes,
		"DefaultNowRoundTrip":       testDefaultNowRoundTrip,
		"NamedConnections":          testNamedConnections,
		"QueryListenerAndObserver":  testQueryListenerAndObserver,
		"QueryLog":                  testQueryLog,
	} {
		t.Run(name, func(t *testing.T) { test(t, tg) })
	}
}

type Post struct {
	ID        int64
	Title     string
	Published bool
	Votes     int64
	Body      []byte
	Note      *string
	Meta      map[string]time.Duration `db:",json"`
	CreatedAt time.Time
	UpdatedAt time.Time
}

type PostCreatedData struct {
	ID int64 `json:"id"`
}

var postCreated = core.Event[PostCreatedData]("post.created")

type AuditInput struct {
	PostID int64 `json:"post_id"`
	Fail   bool  `json:"fail"`
}

type auditFailed struct{ core.Conflict[auditFailed] }

// App is an app of the suite on an isolated database, with a posts and an
// audits table.
type App struct {
	t         *testing.T
	App       *core.App
	DB        *dbtest.DB
	audit     *core.Command[AuditInput, core.NoOutput]
	mu        sync.Mutex
	delivered []int64
}

// NewApp returns an app on an isolated part of tg's database, with a pool of
// maxConns connections, closed when the test ends. configure changes the
// configuration further.
func NewApp(t *testing.T, tg Target, maxConns int, configure ...func(*origo.Config)) *App {
	t.Helper()
	p := &App{t: t}
	opts, d := dbtest.Isolate(t, origo.Options[core.App]{
		Env: origo.NewEnv(map[string]string{"DATABASE_URL": tg.URL}),
		Configure: func(cfg *origo.Config, _ *origo.Env) {
			c := origo.Section[db.Config](cfg)
			c.Drivers = []db.Driver{tg.Driver}
			c.MaxConnections, c.MaxIdleConnections = maxConns, maxConns
			c.Models = []db.Model{model.Of[Post]()}
			for _, f := range configure {
				f(cfg)
			}
		},
		Register: func(a *core.App) {
			a.ON(postCreated).Command(func(ctx context.Context, in PostCreatedData) (core.NoOutput, core.NoErrors) {
				var n int64
				if err := db.SelectOne(ctx, &n, "SELECT count(*) FROM posts WHERE id = $1", in.ID); err != nil || n != 1 {
					t.Errorf("listener does not see the committed row: %d, %v", n, err)
				}
				p.mu.Lock()
				p.delivered = append(p.delivered, in.ID)
				p.mu.Unlock()
				return core.NoOutput{}, nil
			})
			p.audit = a.Command(func(ctx context.Context, in AuditInput) (core.NoOutput, core.Err[auditFailed]) {
				if err := db.Table("audits").Insert(ctx, db.Values{"post_id": in.PostID}); err != nil {
					return core.NoOutput{}, err
				}
				if in.Fail {
					return core.NoOutput{}, auditFailed{}
				}
				return core.NoOutput{}, nil
			})
		},
	})
	app, err := origo.New(opts)
	if err != nil {
		t.Fatal(err)
	}
	p.App, p.DB = app, d
	t.Cleanup(func() {
		if err := app.Close(context.Background()); err != nil {
			t.Error(err)
		}
	})
	if err := d.Setup(func(ctx context.Context) error {
		if err := schema.Create(ctx, "posts", func(t *schema.Blueprint) {
			t.ID()
			t.String("title").Unique()
			t.Boolean("published").Default(false)
			t.BigInteger("votes").Default(0)
			t.Binary("body").Nullable()
			t.Text("note").Nullable()
			t.JSON("meta").Nullable()
			t.Timestamp("created_at")
			t.Timestamp("updated_at")
		}); err != nil {
			return err
		}
		return schema.Create(ctx, "audits", func(t *schema.Blueprint) {
			t.ID()
			t.BigInteger("post_id")
		})
	}); err != nil {
		t.Fatal(err)
	}
	return p
}

// Run runs body with a context of the app, as a command would.
func (p *App) Run(body func(context.Context) error) error {
	p.t.Helper()
	return p.DB.Run(body)
}

func testPingRawAndModel(t *testing.T, tg Target) {
	p := NewApp(t, tg, 1)
	err := p.Run(func(ctx context.Context) error {
		if err := db.Ping(ctx); err != nil {
			return err
		}
		note := "n"
		post := Post{Title: "first", Body: []byte{0, 1, 2}, Note: &note, Meta: map[string]time.Duration{"ttl": 90 * time.Second}}
		if err := model.Create(ctx, &post); err != nil {
			return err
		}
		if post.ID == 0 || post.CreatedAt.IsZero() {
			t.Errorf("not refreshed: %+v", post)
		}
		if err := model.Create(ctx, &Post{Title: "second", Votes: 200, Published: true}); err != nil {
			return err
		}
		got, err := model.Find[Post](ctx, post.ID)
		if err != nil {
			return err
		}
		if string(got.Body) != "\x00\x01\x02" || *got.Note != "n" || got.Meta["ttl"] != 90*time.Second {
			t.Errorf("round trip: %+v", got)
		}
		var nullNote struct{ Note *string }
		if err := db.SelectOne(ctx, &nullNote, "SELECT note FROM posts WHERE title = $1", "second"); err != nil || nullNote.Note != nil {
			t.Errorf("NULL = %v, %v", nullNote.Note, err)
		}
		var n int64
		if err := db.SelectOne(ctx, &n, "SELECT CAST(note AS integer) FROM posts WHERE title = $1", "second"); err == nil {
			t.Error("NULL scanned into int64")
		}
		// The pool has one connection: a scan error must have released it.
		var titles []string
		if err := db.Table("posts").Select("title").Where(db.Eq("published", true), db.GT("votes", 100)).OrderBy("id").Get(ctx, &titles); err != nil {
			return err
		}
		posts, err := model.Query[Post]().Where(db.Eq("published", true), db.GT("votes", 100)).OrderBy("id").Get(ctx)
		if err != nil {
			return err
		}
		if len(titles) != 1 || titles[0] != "second" || len(posts) != 1 || posts[0].Title != "second" {
			t.Errorf("table %v model %v", titles, posts)
		}
		if err := model.Update(ctx, &post, db.Values{"title": "renamed"}); err != nil {
			return err
		}
		if c, err := db.Table("posts").Where(db.StartsWith("title", "ren")).Count(ctx); err != nil || c != 1 {
			t.Errorf("count = %d, %v", c, err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func testConflictAndCancellation(t *testing.T, tg Target) {
	p := NewApp(t, tg, 1)
	err := p.Run(func(ctx context.Context) error {
		if err := model.Create(ctx, &Post{Title: "dup"}); err != nil {
			return err
		}
		err := model.Create(ctx, &Post{Title: "dup"})
		var e *db.Error
		if !errors.Is(err, db.ErrConflict) || !errors.As(err, &e) || e.SQLState != "23505" || strings.Contains(err.Error(), "dup") {
			t.Errorf("unique violation = %v", err)
		}
		cctx, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
		defer cancel()
		_, err = db.Exec(cctx, tg.SlowSQL)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("canceled = %v", err)
		}
		return db.Ping(ctx)
	})
	if err != nil {
		t.Fatal(err)
	}
}

func testTransactionRollbackAndEvents(t *testing.T, tg Target) {
	p := NewApp(t, tg, 1)
	place := func(ctx context.Context, fail bool) error {
		return db.Transaction(ctx, func(txctx context.Context) error {
			post := Post{Title: "placed"}
			if err := model.Create(txctx, &post); err != nil {
				return err
			}
			if err := postCreated.Dispatch(txctx, PostCreatedData{ID: post.ID}); err != nil {
				return err
			}
			_, err := p.audit.Call(txctx, AuditInput{PostID: post.ID, Fail: fail})
			return err
		})
	}
	err := p.Run(func(ctx context.Context) error {
		if err := place(ctx, true); err == nil {
			t.Error("failing audit committed")
		}
		var posts, audits int64
		_ = db.SelectOne(ctx, &posts, "SELECT count(*) FROM posts")
		_ = db.SelectOne(ctx, &audits, "SELECT count(*) FROM audits")
		if posts != 0 || audits != 0 || len(p.delivered) != 0 {
			t.Errorf("after rollback: %d posts, %d audits, delivered %v", posts, audits, p.delivered)
		}
		if err := place(ctx, false); err != nil {
			return err
		}
		if len(p.delivered) != 1 {
			t.Errorf("delivered %v", p.delivered)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func testSavepoints(t *testing.T, tg Target) {
	p := NewApp(t, tg, 1)
	err := p.Run(func(ctx context.Context) error {
		return db.Transaction(ctx, func(ctx context.Context) error {
			_ = db.Table("audits").Insert(ctx, db.Values{"post_id": 1})
			if err := db.Transaction(ctx, func(ctx context.Context) error {
				_ = db.Table("audits").Insert(ctx, db.Values{"post_id": 2})
				return errors.New("inner fails")
			}); err == nil {
				t.Error("inner error lost")
			}
			return db.Table("audits").Insert(ctx, db.Values{"post_id": 3})
		})
	})
	var ids []int64
	_ = p.Run(func(ctx context.Context) error {
		return db.Select(ctx, &ids, "SELECT post_id FROM audits ORDER BY post_id")
	})
	if err != nil || len(ids) != 2 || ids[0] != 1 || ids[1] != 3 {
		t.Fatalf("err %v rows %v", err, ids)
	}
}
