package db_test

import (
	"context"
	"database/sql/driver"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/core"
	db "github.com/go-origo/origo/database"
)

type PostCreatedData struct {
	ID int64 `json:"id"`
}

var postCreated = core.Event[PostCreatedData]("post.created")

type AuditInput struct {
	PostID int64 `json:"post_id"`
}

// eventApp is an app with a post.created listener, a broker, an audit command
// and a body command.
type eventApp struct {
	*harness
	mu        sync.Mutex
	delivered []int64
	published []string
	reported  []error
	audit     *core.Command[AuditInput, core.NoOutput]
	auditFail bool
}

func (e *eventApp) seen() ([]int64, []string, []error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return slices.Clone(e.delivered), slices.Clone(e.published), slices.Clone(e.reported)
}

type auditFailed struct{ core.Conflict[auditFailed] }

func newEventApp(t *testing.T, rec *recorder) *eventApp {
	t.Helper()
	e := &eventApp{harness: &harness{t: t, rec: rec}}
	broker := core.NewMemoryBroker()
	unsub, _ := broker.Subscribe(t.Context(), "post.created", func(b []byte) {
		e.mu.Lock()
		e.published = append(e.published, string(b))
		e.mu.Unlock()
	})
	t.Cleanup(unsub)
	app, err := origo.New(origo.Options[core.App]{
		Env:    origo.NewEnv(map[string]string{"DATABASE_URL": "fake://h/d"}),
		Config: origo.Config{Broker: broker, Broadcast: []core.EventSpec{postCreated}},
		Configure: func(cfg *origo.Config, _ *origo.Env) {
			c := origo.Section[db.Config](cfg)
			c.Drivers = []db.Driver{fakeDriver(rec)}
			c.MaxConnections, c.MaxIdleConnections = 1, 1
			c.AfterCommitError = func(_ context.Context, err error) {
				e.mu.Lock()
				e.reported = append(e.reported, err)
				e.mu.Unlock()
			}
		},
		Register: func(a *core.App) {
			a.ON(postCreated).Command(func(ctx context.Context, p PostCreatedData) (core.NoOutput, core.NoErrors) {
				e.mu.Lock()
				e.delivered = append(e.delivered, p.ID)
				e.mu.Unlock()
				return core.NoOutput{}, nil
			})
			e.audit = a.Command(func(ctx context.Context, in AuditInput) (core.NoOutput, core.Err[auditFailed]) {
				if _, err := db.Exec(ctx, "INSERT INTO audits (post_id) VALUES ($1)", in.PostID); err != nil {
					return core.NoOutput{}, err
				}
				if e.auditFail {
					return core.NoOutput{}, auditFailed{}
				}
				return core.NoOutput{}, nil
			})
			e.cmd = a.Command(func(ctx context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
				e.err = e.body(ctx)
				return core.NoOutput{}, nil
			})
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	e.app = app
	t.Cleanup(func() { _ = app.Close(context.Background()) })
	return e
}

// Without AfterCommitError, a failure after the commit goes where the app reports errors.
func TestAfterCommitFailureIsReported(t *testing.T) {
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.DiscardHandler))
	t.Cleanup(func() { slog.SetDefault(prev) })
	boom := errors.New("boom")
	var reported []error
	report := func(_ context.Context, err error) { reported = append(reported, err) }
	h := newHarnessWith(t, &recorder{}, origo.Config{Errors: origo.Errors{Report: report}}, nil)
	err := h.run(func(ctx context.Context) error {
		return db.Transaction(ctx, func(ctx context.Context) error {
			return db.AfterCommit(ctx, func(context.Context) error { return boom })
		})
	})
	if err != nil || !slices.Equal(reported, []error{boom}) {
		t.Errorf("err %v, reported %v, want boom", err, reported)
	}
}

// place is the "atomic nested commands" example: insert, dispatch, audit.
func (e *eventApp) place(ctx context.Context, opts ...db.TxOption) error {
	return db.Transaction(ctx, func(txctx context.Context) error {
		if _, err := db.Exec(txctx, "INSERT INTO posts (title) VALUES ($1)", "t"); err != nil {
			return err
		}
		if err := postCreated.Dispatch(txctx, PostCreatedData{ID: 7}); err != nil {
			return err
		}
		_, err := e.audit.Call(txctx, AuditInput{PostID: 7})
		return err
	}, opts...)
}

func TestNestedCallCommitsAndDelivers(t *testing.T) {
	rec := &recorder{}
	e := newEventApp(t, rec)
	if err := e.run(func(ctx context.Context) error { return e.place(ctx) }); err != nil {
		t.Fatal(err)
	}
	want := []string{"BEGIN", "INSERT INTO posts (title) VALUES ($1)", "INSERT INTO audits (post_id) VALUES ($1)", "COMMIT"}
	if got := rec.statements(); !slices.Equal(got, want) {
		t.Fatalf("statements = %q", got)
	}
	if d, p, _ := e.seen(); !slices.Equal(d, []int64{7}) || !slices.Equal(p, []string{`{"id":7}`}) {
		t.Fatalf("delivered %v published %v", d, p)
	}
}

func TestNestedCallFailureRollsBack(t *testing.T) { // DB-008
	rec := &recorder{}
	e := newEventApp(t, rec)
	e.auditFail = true
	err := e.run(func(ctx context.Context) error { return e.place(ctx) })
	if _, ok := errors.AsType[auditFailed](err); !ok {
		t.Fatalf("err = %v, want the typed audit failure", err)
	}
	if got := rec.statements(); got[len(got)-1] != "ROLLBACK" || slices.Contains(got, "COMMIT") {
		t.Fatalf("statements = %q", got)
	}
	if d, p, _ := e.seen(); len(d)+len(p) != 0 {
		t.Fatalf("rolled back event escaped: %v %v", d, p)
	}
}

func TestEventsOutsideTransactionUnchanged(t *testing.T) {
	e := newEventApp(t, &recorder{})
	err := e.run(func(ctx context.Context) error {
		if err := postCreated.Dispatch(ctx, PostCreatedData{ID: 1}); err != nil {
			return err
		}
		if d, _, _ := e.seen(); len(d) != 1 {
			t.Errorf("not delivered synchronously: %v", d)
		}
		return postCreated.Dispatch(db.Outside(ctx), PostCreatedData{ID: 2})
	})
	if d, p, _ := e.seen(); err != nil || !slices.Equal(d, []int64{1, 2}) || len(p) != 2 {
		t.Fatalf("err %v delivered %v published %v", err, d, p)
	}
}

func TestCallbackOrderWithSavepoints(t *testing.T) { // DB-007
	rec := &recorder{}
	e := newEventApp(t, rec)
	var got []string
	add := func(s string) func(context.Context) error {
		return func(context.Context) error { got = append(got, s); return nil }
	}
	errC := errors.New("C failed")
	err := e.run(func(ctx context.Context) error {
		return db.Transaction(ctx, func(ctx context.Context) error {
			_ = db.AfterCommit(ctx, add("A"))
			if err := db.Transaction(ctx, func(ctx context.Context) error { return db.AfterCommit(ctx, add("B")) }); err != nil {
				return err
			}
			if err := db.Transaction(ctx, func(ctx context.Context) error {
				_ = db.AfterCommit(ctx, add("C"))
				return errC
			}); !errors.Is(err, errC) {
				return err
			}
			_ = db.AfterCommit(ctx, add("D"))
			if len(got) != 0 {
				t.Errorf("callbacks ran before commit: %v", got)
			}
			return nil
		})
	})
	if err != nil || !slices.Equal(got, []string{"A", "B", "D"}) {
		t.Fatalf("err %v callbacks %v", err, got)
	}
	want := []string{"BEGIN", "SAVEPOINT origo_sp_1", "RELEASE SAVEPOINT origo_sp_1", "SAVEPOINT origo_sp_2",
		"ROLLBACK TO SAVEPOINT origo_sp_2", "RELEASE SAVEPOINT origo_sp_2", "COMMIT"}
	if s := rec.statements(); !slices.Equal(s, want) {
		t.Fatalf("statements = %q", s)
	}
	// AfterCommit outside a transaction runs now and returns its error.
	if err := e.run(func(ctx context.Context) error {
		return db.AfterCommit(ctx, func(context.Context) error { return errC })
	}); !errors.Is(err, errC) {
		t.Fatalf("immediate AfterCommit = %v", err)
	}
}

func TestSavepointCleanupFailureForbidsCommit(t *testing.T) {
	rec := &recorder{exec: func(q string, _ []driver.Value) (int64, error) {
		if strings.HasPrefix(q, "ROLLBACK TO") {
			return 0, errors.New("connection hiccup")
		}
		return 1, nil
	}}
	e := newEventApp(t, rec)
	err := e.run(func(ctx context.Context) error {
		return db.Transaction(ctx, func(ctx context.Context) error {
			_ = db.Transaction(ctx, func(context.Context) error { return errors.New("swallowed") })
			return nil
		})
	})
	if !errors.Is(err, db.ErrTransactionEnded) {
		t.Fatalf("err = %v", err)
	}
	if s := rec.statements(); slices.Contains(s, "COMMIT") || s[len(s)-1] != "ROLLBACK" {
		t.Fatalf("statements = %q", s)
	}
}

func TestRetrySerializationFailure(t *testing.T) { // DB-009
	attempts := 0
	rec := &recorder{exec: func(q string, _ []driver.Value) (int64, error) {
		if strings.HasPrefix(q, "INSERT INTO posts") {
			attempts++
			if attempts == 1 {
				return 0, &sqlStateErr{"40001"}
			}
		}
		return 1, nil
	}}
	e := newEventApp(t, rec)
	if err := e.run(func(ctx context.Context) error { return e.place(ctx, db.Attempts(2)) }); err != nil {
		t.Fatal(err)
	}
	if d, p, _ := e.seen(); attempts != 2 || !slices.Equal(d, []int64{7}) || len(p) != 1 {
		t.Fatalf("attempts %d delivered %v published %v", attempts, d, p)
	}
	// Without Attempts there is no retry.
	attempts = 0
	err := e.run(func(ctx context.Context) error { return e.place(ctx) })
	var de *db.Error
	if !errors.As(err, &de) || de.SQLState != "40001" || attempts != 1 {
		t.Fatalf("err %v attempts %d", err, attempts)
	}
}

func TestAmbiguousCommitNotRetried(t *testing.T) { // DB-010
	rec := &recorder{exec: func(q string, _ []driver.Value) (int64, error) {
		if q == "COMMIT" {
			return 0, errors.New("connection lost")
		}
		return 1, nil
	}}
	e := newEventApp(t, rec)
	ran := false
	err := e.run(func(ctx context.Context) error {
		return db.Transaction(ctx, func(ctx context.Context) error {
			return db.AfterCommit(ctx, func(context.Context) error { ran = true; return nil })
		}, db.Attempts(3))
	})
	begins := 0
	for _, s := range rec.statements() {
		if s == "BEGIN" {
			begins++
		}
	}
	if err == nil || ran || begins != 1 {
		t.Fatalf("err %v callback ran %v begins %d", err, ran, begins)
	}
}

func TestExpiredTransactionContext(t *testing.T) { // DB-011
	rec := &recorder{}
	e := newEventApp(t, rec)
	var stale context.Context
	err := e.run(func(ctx context.Context) error {
		if err := db.Transaction(ctx, func(txctx context.Context) error { stale = txctx; return nil }); err != nil {
			return err
		}
		n := len(rec.statements())
		_, err := db.Exec(stale, "Q")
		if len(rec.statements()) != n {
			t.Errorf("stale context ran SQL")
		}
		if err2 := db.AfterCommit(stale, func(context.Context) error { return nil }); !errors.Is(err2, db.ErrTransactionEnded) {
			t.Errorf("AfterCommit on stale = %v", err2)
		}
		return err
	})
	if !errors.Is(err, db.ErrTransactionEnded) {
		t.Fatalf("err = %v", err)
	}
}

func TestAfterCommitFailureReported(t *testing.T) { // DB-012
	e := newEventApp(t, &recorder{})
	boom := errors.New("boom")
	var second bool
	err := e.run(func(ctx context.Context) error {
		return db.Transaction(ctx, func(ctx context.Context) error {
			_ = db.AfterCommit(ctx, func(context.Context) error { return boom })
			_ = db.AfterCommit(ctx, func(context.Context) error { panic("kaboom") })
			return db.AfterCommit(ctx, func(post context.Context) error {
				second = true
				if _, err := db.Exec(post, "SELECT 1"); err != nil {
					t.Errorf("post-commit context still bound to the transaction: %v", err)
				}
				return nil
			})
		})
	})
	_, _, reported := e.seen()
	if err != nil || !second || len(reported) != 2 || !errors.Is(reported[0], boom) || !strings.Contains(reported[1].Error(), "kaboom") {
		t.Fatalf("err %v second %v reported %v", err, second, reported)
	}
}

func TestPanicRollsBack(t *testing.T) {
	rec := &recorder{}
	e := newEventApp(t, rec)
	var recovered any
	_ = e.run(func(ctx context.Context) error {
		defer func() { recovered = recover() }()
		return db.Transaction(ctx, func(ctx context.Context) error {
			_ = postCreated.Dispatch(ctx, PostCreatedData{ID: 1})
			panic("bug")
		})
	})
	if s := rec.statements(); recovered != "bug" || s[len(s)-1] != "ROLLBACK" {
		t.Fatalf("recovered %v statements %q", recovered, s)
	}
	if d, _, _ := e.seen(); len(d) != 0 {
		t.Fatalf("delivered %v", d)
	}
}

func TestConcurrentUseRejected(t *testing.T) {
	release := make(chan struct{})
	entered := make(chan struct{})
	rec := &recorder{exec: func(q string, _ []driver.Value) (int64, error) {
		if q == "SLOW" {
			close(entered)
			<-release
		}
		return 1, nil
	}}
	e := newEventApp(t, rec)
	err := e.run(func(ctx context.Context) error {
		return db.Transaction(ctx, func(ctx context.Context) error {
			done := make(chan error)
			go func() { _, err := db.Exec(ctx, "SLOW"); done <- err }()
			<-entered
			_, err := db.Exec(ctx, "OTHER")
			close(release)
			if !errors.Is(err, db.ErrInvalidQuery) || !strings.Contains(err.Error(), "in use") {
				t.Errorf("concurrent Exec = %v", err)
			}
			return <-done
		})
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestCrossAppTransactionRejected(t *testing.T) {
	e1 := newEventApp(t, &recorder{})
	e2 := newEventApp(t, &recorder{})
	var got error
	e2.body = func(ctx context.Context) error { _, got = db.Exec(ctx, "Q"); return nil }
	err := e1.run(func(ctx context.Context) error {
		return db.Transaction(ctx, func(txctx context.Context) error {
			_, err := e2.cmd.Call(txctx, core.NoInput{})
			return err
		})
	})
	if err != nil || !errors.Is(got, db.ErrTransactionEnded) {
		t.Fatalf("err %v, cross-app Exec = %v", err, got)
	}
}
