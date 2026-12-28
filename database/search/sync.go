package search

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/go-origo/origo/cache"
	"github.com/go-origo/origo/core"
	db "github.com/go-origo/origo/database"
	"github.com/go-origo/origo/database/internal/plan"
	"github.com/go-origo/origo/internal/channel"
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
// failures are only reported, since the rows are already saved.
func written(ctx context.Context, d *plan.Desc, keys []any, columns []string) {
	s, err := module.From(ctx)
	if err != nil {
		return
	}
	ix, ok := s.byType[d.Type]
	if !ok || !s.keeps() || !ix.affected(columns) {
		return
	}
	failed := func(ctx context.Context, key any, err error) {
		core.ReportFailure(channel.Key{}, ctx, "search: a row is saved but its index is not up to date: call search.Sync or run search:import", err, "index", ix.Name, "key", key)
	}
	// The caller may give up, but the deadline of a transaction's after-commit work
	// holds, so that an engine that hangs does not hold up the request per row.
	err = db.AfterCommit(context.WithoutCancel(ctx), func(ctx context.Context) error {
		ctx, cancel := context.WithTimeout(ctx, syncTimeout)
		defer cancel()
		for _, key := range keys {
			if err := s.syncRow(ctx, ix, key); err != nil {
				failed(ctx, key, err)
			}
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
// Sync locks no row unless it is the only one: when one of several is saved
// meanwhile, the index may keep what Sync read before, until the next write or
// Sync of the row.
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
			if len(keys) == 1 {
				return s.syncRow(ctx, ix, keys[0])
			}
			return s.sync(ctx, ix, keys)
		})
	})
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
	err = s.sync(ctx, ix, []any{key})
	// A lost lock means that this sync outlived it and says nothing to the caller.
	if rerr := lock.Release(ctx); !errors.Is(rerr, cache.ErrLockLost) {
		err = errors.Join(err, rerr)
	}
	return err
}

// sync makes the index hold the rows with keys as the database has them.
func (s *state) sync(ctx context.Context, ix *index, keys []any) error {
	rows, err := ix.read(ctx, ix.Key.Column, keys)
	if err != nil {
		return err
	}
	docs := make([]Document, len(rows))
	found := make(map[any]bool, len(rows))
	for i, row := range rows {
		if docs[i], err = ix.document(row); err != nil {
			return err
		}
		found[docs[i].Key] = true
	}
	var missing []any
	for _, key := range keys {
		k, err := value(key)
		if err != nil {
			return err
		}
		if !found[k] {
			missing = append(missing, k)
		}
	}
	if len(docs) > 0 {
		if err := s.engine.Upsert(ctx, &ix.Index, docs); err != nil {
			return err
		}
	}
	if len(missing) == 0 {
		return nil
	}
	return s.engine.Delete(ctx, &ix.Index, missing)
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
