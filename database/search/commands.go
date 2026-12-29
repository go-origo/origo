package search

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"

	"github.com/go-origo/origo/cli"
	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/channel"
)

type (
	// IndexInput is the input of search:index.
	IndexInput struct {
		// Model is a searchable model, by its table or type: posts, Post or
		// models.Post. Empty means all of them.
		Model string `json:"model,omitzero"`
	}
	// ImportInput is the input of search:import.
	ImportInput struct {
		// Model is a searchable model, by its table or type.
		Model string `json:"model" validate:"required"`
		// Fresh removes every document of the index first.
		Fresh bool `json:"fresh,omitzero"`
	}
	// FlushInput is the input of search:flush.
	FlushInput struct {
		// Model is a searchable model, by its table or type.
		Model string `json:"model" validate:"required"`
	}
	// DeleteIndexInput is the input of search:delete-index.
	DeleteIndexInput struct {
		// Name is a searchable model, or the name of an index that no model has any
		// more, with or without SEARCH_PREFIX.
		Name string `json:"name" validate:"required"`
	}
	// IndexOutput is what a command did to an index.
	IndexOutput struct {
		Index string `json:"index"`
		// Status is synced, imported, flushed, deleted, missing for an index that
		// search:delete-index did not find, or skipped on an engine that keeps none.
		Status string `json:"status"`
		// Rows is how many rows search:import sent.
		Rows int `json:"rows,omitzero"`
	}
	// IndexesOutput is the output of search:index.
	IndexesOutput struct {
		Indexes []IndexOutput `json:"indexes"`
	}
	// UnknownModel is the failure of a command for a name that is not a searchable
	// model.
	UnknownModel struct {
		core.NotFound[UnknownModel]
		// Models are the names to choose from.
		Models string `json:"models"`
	}
	// EngineFailed is the failure of a command whose engine did not do its part.
	EngineFailed struct {
		core.Unavailable[EngineFailed]
		reason string
	}
)

// Error names the searchable models.
func (e UnknownModel) Error() string {
	if e.Models == "" {
		return "search.Config.Models has no model"
	}
	return "no such searchable model: use one of " + e.Models
}

// Error returns what the engine answered.
func (e EngineFailed) Error() string { return e.reason }

// Search is the extension that adds the commands of search. Embed it in App, next to core.Core:
//
//	type App struct {
//		core.Core[App]
//		search.Search[App]
//	}
//
// It adds CLI-only commands to an app with the cli channel:
//
//   - search:index [MODEL] creates the index of one or each searchable model and
//     sends its settings: run it on every deployment;
//   - search:import MODEL [--fresh] sends every row that a search may find, 500 at
//     a time. --fresh empties the index first, and so removes what it holds of rows
//     that are gone, but searches find less until it ends. It locks no row: when
//     the app saves one that it has read but not sent yet, the index keeps the old
//     one until its next write or import. A row whose key the engine does not
//     accept fails the import, which names it, after all the others are sent;
//   - search:flush MODEL empties the index;
//   - search:delete-index NAME deletes it, or one that no model has any more. Both
//     ask to confirm, unless --yes says so.
//
// They wait until the engine has applied the change. On the database and discard
// engines they do nothing.
type Search[S any] struct{ core.Ext[S] }

// Setup registers the commands of search in an app with the cli channel.
func (*Search[S]) Setup(app *core.App) error {
	if app.HasChannel(channel.Key{}, "cli") {
		register(app)
	}
	return nil
}

// register adds the commands that Search documents.
func register(app *core.App) {
	app.CLI("search:index").
		Doc(core.Doc{Summary: "Create the search indexes and send their settings"}).
		Command(func(ctx context.Context, in IndexInput) (IndexesOutput, core.Err2[UnknownModel, EngineFailed]) {
			out, err := indexCmd(WithWait(ctx), in)
			return out, err
		})
	app.CLI("search:import").
		Doc(core.Doc{Summary: "Send the rows of a model to its search index"}).
		Command(func(ctx context.Context, in ImportInput) (IndexOutput, core.Err2[UnknownModel, EngineFailed]) {
			out, err := importCmd(WithWait(ctx), in)
			return out, err
		})
	app.CLI("search:flush", cli.Confirm("Remove every document of the search index?")).
		Doc(core.Doc{Summary: "Remove every document of a model's search index"}).
		Command(func(ctx context.Context, in FlushInput) (IndexOutput, core.Err2[UnknownModel, EngineFailed]) {
			out, err := change(WithWait(ctx), in.Model, "flushed", func(ctx context.Context, s *state, ix *index) error {
				return failed(s.engine.Flush(ctx, &ix.Index))
			})
			return out, err
		})
	app.CLI("search:delete-index", cli.Confirm("Delete the search index?")).
		Doc(core.Doc{Summary: "Delete a search index"}).
		Command(func(ctx context.Context, in DeleteIndexInput) (IndexOutput, core.Err[EngineFailed]) {
			out, err := deleteCmd(WithWait(ctx), in)
			return out, err
		})
}

// failed returns err as an EngineFailed. Errors of an engine hold no secret; see
// Engine.
func failed(err error) error {
	if err == nil {
		return nil
	}
	return EngineFailed{reason: err.Error()}
}

// change runs do on the index of the model called name.
func change(ctx context.Context, name, status string, do func(context.Context, *state, *index) error) (IndexOutput, error) {
	s, err := module.From(ctx)
	if err != nil {
		return IndexOutput{}, err
	}
	ix, ok := s.lookup(name)
	if !ok {
		return IndexOutput{}, UnknownModel{Models: s.names()}
	}
	if !s.keeps() {
		return IndexOutput{Index: ix.Name, Status: "skipped"}, nil
	}
	if err := do(ctx, s, ix); err != nil {
		return IndexOutput{}, err
	}
	return IndexOutput{Index: ix.Name, Status: status}, nil
}

func indexCmd(ctx context.Context, in IndexInput) (IndexesOutput, error) {
	s, err := module.From(ctx)
	if err != nil {
		return IndexesOutput{}, err
	}
	names := []string{in.Model}
	if in.Model == "" {
		names = names[:0]
		for _, ix := range s.models {
			names = append(names, ix.Name)
		}
	}
	out := IndexesOutput{Indexes: []IndexOutput{}}
	for _, name := range names {
		done, err := change(ctx, name, "synced", func(ctx context.Context, s *state, ix *index) error {
			return failed(s.engine.SyncIndex(ctx, &ix.Index))
		})
		if err != nil {
			return out, err
		}
		out.Indexes = append(out.Indexes, done)
	}
	return out, nil
}

func importCmd(ctx context.Context, in ImportInput) (IndexOutput, error) {
	sent := 0
	refused := &KeyError{}
	out, err := change(ctx, in.Model, "imported", func(ctx context.Context, s *state, ix *index) error {
		if in.Fresh {
			if err := s.engine.Flush(ctx, &ix.Index); err != nil {
				return failed(err)
			}
		}
		return ix.each(ctx, nil, func(rows []reflect.Value) error {
			docs := make([]Document, len(rows))
			for i, row := range rows {
				var err error
				if docs[i], err = ix.document(row); err != nil {
					return err
				}
			}
			err := s.engine.Upsert(ctx, &ix.Index, docs)
			if e, ok := errors.AsType[*KeyError](err); ok {
				refused.Keys, refused.Rule = append(refused.Keys, e.Keys...), e.Rule
				sent -= len(e.Keys)
			} else if err != nil {
				return failed(err)
			}
			sent += len(rows)
			return nil
		})
	})
	if err == nil && len(refused.Keys) > 0 {
		return IndexOutput{}, EngineFailed{reason: fmt.Sprintf("%v; the other %d rows are imported", refused, sent)}
	}
	out.Rows = sent
	return out, err
}

func deleteCmd(ctx context.Context, in DeleteIndexInput) (IndexOutput, error) {
	s, err := module.From(ctx)
	if err != nil {
		return IndexOutput{}, err
	}
	name := in.Name
	if ix, ok := s.lookup(name); ok {
		name = ix.Name
	} else if !strings.HasPrefix(name, s.prefix) {
		name = s.prefix + name
	}
	if !s.keeps() {
		return IndexOutput{Index: name, Status: "skipped"}, nil
	}
	existed, err := s.engine.DeleteIndex(ctx, name)
	if err != nil {
		return IndexOutput{}, failed(err)
	}
	if !existed {
		return IndexOutput{Index: name, Status: "missing"}, nil
	}
	return IndexOutput{Index: name, Status: "deleted"}, nil
}
