package search

import (
	"context"
	"errors"
	"log/slog"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/go-origo/origo/cache"
	db "github.com/go-origo/origo/database"
	"github.com/go-origo/origo/database/internal/plan"
)

const (
	// chunkSize is how many rows are read and sent to an engine at once.
	chunkSize = 500
	// syncTimeout bounds the sync of a write outside a transaction, as the database
	// bounds the work after a commit. lockTTL outlasts it.
	syncTimeout = 30 * time.Second
	lockTTL     = time.Minute
	lockWait    = 10 * time.Second
)

func init() { plan.Written = written }

// written updates the index after a write of a model: see plan.Written. Its
// failures are only logged, since the rows are already saved.
func written(ctx context.Context, d *plan.Desc, keys []any, columns []string) {
	s, err := module.From(ctx)
	if err != nil {
		return
	}
	ix, ok := s.byType[d.Type]
	if !ok || !s.keeps() || !ix.affected(columns) {
		return
	}
	failed := func(ctx context.Context, keys []any, err error) {
		slog.ErrorContext(ctx, "search: rows are saved but their index is not up to date: call search.Sync or run search:import", "index", ix.Name, "keys", keys, "error", err)
	}
	// The caller may give up, but the deadline of a transaction's after-commit work
	// holds, so that an engine that hangs does not hold up the request per write.
	err = db.AfterCommit(context.WithoutCancel(ctx), func(ctx context.Context) error {
		ctx, cancel := context.WithTimeout(ctx, syncTimeout)
		defer cancel()
		for left := keys; len(left) > 0; {
			n := min(len(left), chunkSize)
			err := s.syncRows(ctx, ix, left[:n])
			if errors.Is(err, ErrUnavailable) {
				n = len(left) // the rest would wait for it too
			}
			if refused, ok := err.(*KeyError); ok { // not one joined with another error, which is about all of them
				failed(ctx, refused.Keys, err)
			} else if err != nil {
				failed(ctx, left[:n], err)
			}
			left = left[n:]
		}
		return nil
	})
	if err != nil {
		failed(ctx, keys, err)
	}
}

// affected reports whether a write of columns, nil for any but an update,
// changes the index. SearchIndexed may read any column.
func (ix *index) affected(columns []string) bool {
	return columns == nil || ix.scoped || slices.ContainsFunc(ix.Fields, func(f Field) bool { return slices.Contains(columns, f.Column) })
}

// Sync updates the index of the rows of models: a query, a model, a pointer to
// one or a slice. Call it after a write that model hooks do not see, such as a
// bulk update:
//
//	posts := model.Query[models.Post]().Where(db.Eq("author_id", id))
//	if _, err := posts.Update(ctx, db.Values{"hidden": true}); err != nil {
//		return err
//	}
//	err := search.Sync(ctx, posts)
//
// It reads the rows again, 500 at a time, and removes those that are gone or
// that SearchIndexed leaves out. A query finds no deleted rows: read them before
// a bulk delete and pass them after it. A query must have no order or limit.
//
// In a transaction Sync runs after the commit, with the 30 seconds that all the
// work after a commit shares, and its error goes to db.Config.AfterCommitError.
// The database and discard engines keep no index: Sync does nothing.
func Sync(ctx context.Context, models any) error {
	s, err := module.From(ctx)
	if err != nil {
		return err
	}
	i := slices.IndexFunc(s.models, func(ix *index) bool { return ix.owns(models) })
	if i < 0 {
		return invalid("Sync takes a model of search.Config.Models, a pointer to one, a slice of them or a query, not %T", models)
	}
	if !s.keeps() {
		return nil
	}
	ix := s.models[i]
	return db.AfterCommit(ctx, func(ctx context.Context) error {
		return ix.each(ctx, models, func(rows []reflect.Value) error {
			keys := make([]any, len(rows))
			for i, row := range rows {
				keys[i] = row.FieldByIndex(ix.Key.path).Interface()
			}
			return s.syncRows(ctx, ix, keys)
		})
	})
}

// syncRows is sync for up to chunkSize rows, without a lock for each. It reads
// them again afterwards: one that changed meanwhile may have reached the engine
// before the old row did, so syncRow sends it once more.
func (s *state) syncRows(ctx context.Context, ix *index, keys []any) error {
	if len(keys) == 1 {
		return s.syncRow(ctx, ix, keys[0])
	}
	sent, err := s.sync(ctx, ix, keys)
	if sent == nil {
		return err
	}
	now, rerr := s.documents(ctx, ix, keys)
	if rerr != nil {
		return errors.Join(err, rerr)
	}
	for _, key := range keys {
		k, _ := value(key) // sync has converted it
		if !reflect.DeepEqual(sent[k], now[k]) {
			err = errors.Join(err, s.syncRow(ctx, ix, key))
		}
	}
	return err
}

// syncRow is sync for one row, under its lock: of two concurrent writes, the
// sync that runs last has read the last row.
func (s *state) syncRow(ctx context.Context, ix *index, key any) error {
	id, err := value(key)
	if err != nil {
		return err
	}
	lock, err := cache.LockWait(ctx, "search:"+ix.Name+":"+text(id), lockTTL, lockWait)
	if err != nil {
		return err
	}
	if lock == nil {
		return errors.New("search: another sync of the row did not end in time")
	}
	_, err = s.sync(ctx, ix, []any{key})
	// A lost lock means that this sync outlived it and says nothing to the caller.
	if rerr := lock.Release(ctx); !errors.Is(rerr, cache.ErrLockLost) {
		err = errors.Join(err, rerr)
	}
	return err
}

// documents returns the documents of the rows with keys by their key, as the
// database has them now.
func (s *state) documents(ctx context.Context, ix *index, keys []any) (map[any]Document, error) {
	rows, err := ix.read(ctx, ix.Key.Column, keys)
	if err != nil {
		return nil, err
	}
	docs := make(map[any]Document, len(rows))
	for _, row := range rows {
		doc, err := ix.document(row)
		if err != nil {
			return nil, err
		}
		docs[doc.Key] = doc
	}
	return docs, nil
}

// sync makes the index hold the rows with keys as the database has them, and
// returns the documents it sent. A *KeyError is the only error with documents.
func (s *state) sync(ctx context.Context, ix *index, keys []any) (map[any]Document, error) {
	found, err := s.documents(ctx, ix, keys)
	if err != nil {
		return nil, err
	}
	docs := make([]Document, 0, len(found))
	var missing []any
	for _, key := range keys {
		k, err := value(key)
		if err != nil {
			return nil, err
		}
		if doc, ok := found[k]; ok {
			docs = append(docs, doc)
		} else {
			missing = append(missing, k)
		}
	}
	var refused error
	if len(docs) > 0 {
		err := s.engine.Upsert(ctx, &ix.Index, docs)
		if _, ok := errors.AsType[*KeyError](err); ok {
			refused = err
		} else if err != nil {
			return nil, err
		}
	}
	if len(missing) > 0 {
		if err := s.engine.Delete(ctx, &ix.Index, missing); err != nil {
			return nil, errors.Join(refused, err)
		}
	}
	return found, refused
}

// lookup returns the index of the model called name, such as Post or
// models.Post, or with the table or index name.
func (s *state) lookup(name string) (*index, bool) {
	for _, ix := range s.models {
		if name == ix.typ.Name() || name == ix.typ.String() || name == ix.desc.Table || name == ix.Name {
			return ix, true
		}
	}
	return nil, false
}

func (s *state) names() string {
	names := make([]string, len(s.models))
	for i, ix := range s.models {
		names[i] = ix.desc.Table
	}
	return strings.Join(names, ", ")
}
