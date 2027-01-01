package feature

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"

	"github.com/go-origo/origo/core"
	db "github.com/go-origo/origo/database"
	"github.com/go-origo/origo/database/schema"
)

// Pair names one stored answer.
type Pair struct {
	// Feature is the name of the flag.
	Feature string
	// Scope is the key of the scope: see KeyOf.
	Scope string
}

// Store keeps the answers, as JSON that it returns unchanged. Its methods run concurrently,
// with the ctx of the call. Their errors must hold no credentials: they are logged, and
// clients see ErrUnavailable. featuretest.StoreContract checks a store.
type Store interface {
	// Get returns the answers of every combination of features and scopes in one read. It
	// leaves out those that are not stored.
	Get(ctx context.Context, features, scopes []string) (map[Pair][]byte, error)
	// Add stores value unless there is an answer already. It returns nil when it stored
	// value, and otherwise the answer that was there. It must check and write in one step:
	// parallel first questions agree because of it.
	Add(ctx context.Context, feature, scope string, value []byte) ([]byte, error)
	// Set stores value, replacing the answer that was there.
	Set(ctx context.Context, feature, scope string, value []byte) error
	// UpdateAll replaces every stored answer of feature with value, and adds none.
	UpdateAll(ctx context.Context, feature string, value []byte) error
	// Forget deletes an answer, if there is one.
	Forget(ctx context.Context, feature, scope string) error
	// Purge deletes every answer of features, and nothing without features.
	Purge(ctx context.Context, features ...string) error
	// Names returns the features that have a stored answer, in any order.
	Names(ctx context.Context) ([]string, error)
}

// MemoryStore keeps the answers in the process, without a limit. Make it with
// NewMemoryStore.
type MemoryStore struct {
	mu        sync.RWMutex
	byFeature map[string]map[string][]byte
}

// NewMemoryStore returns an empty store.
func NewMemoryStore() *MemoryStore { return &MemoryStore{byFeature: map[string]map[string][]byte{}} }

// scopeMap returns the answers of feature by scope, to write to. The caller holds the lock.
func (m *MemoryStore) scopeMap(feature string) map[string][]byte {
	byScope := m.byFeature[feature]
	if byScope == nil {
		if m.byFeature == nil {
			m.byFeature = map[string]map[string][]byte{}
		}
		byScope = map[string][]byte{}
		m.byFeature[feature] = byScope
	}
	return byScope
}

// Get implements Store.
func (m *MemoryStore) Get(_ context.Context, features, scopes []string) (map[Pair][]byte, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	found := map[Pair][]byte{}
	for _, feature := range features {
		byScope := m.byFeature[feature]
		for _, scope := range scopes {
			if value, ok := byScope[scope]; ok {
				found[Pair{feature, scope}] = slices.Clone(value)
			}
		}
	}
	return found, nil
}

// getAnswers is the read of the function getAnswers. The caller must not change the values,
// which are those of the store: it replaces a value and never writes to one.
func (m *MemoryStore) getAnswers(features, scopes []string) map[Pair][]byte {
	m.mu.RLock()
	defer m.mu.RUnlock()
	found := make(map[Pair][]byte, len(features))
	paused := m.byFeature[pausedFeature]
	for _, feature := range features {
		if value, ok := paused[feature]; ok {
			found[Pair{pausedFeature, feature}] = value
		}
		byScope := m.byFeature[feature]
		for _, scope := range scopes {
			if value, ok := byScope[scope]; ok {
				found[Pair{feature, scope}] = value
			}
		}
	}
	return found
}

// Add implements Store.
func (m *MemoryStore) Add(_ context.Context, feature, scope string, value []byte) ([]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	byScope := m.scopeMap(feature)
	if earlier, ok := byScope[scope]; ok {
		return slices.Clone(earlier), nil
	}
	byScope[scope] = slices.Clone(value)
	return nil, nil
}

// Set implements Store.
func (m *MemoryStore) Set(_ context.Context, feature, scope string, value []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.scopeMap(feature)[scope] = slices.Clone(value)
	return nil
}

// UpdateAll implements Store.
func (m *MemoryStore) UpdateAll(_ context.Context, feature string, value []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	value = slices.Clone(value)
	byScope := m.byFeature[feature]
	for scope := range byScope {
		byScope[scope] = value
	}
	return nil
}

// Forget implements Store.
func (m *MemoryStore) Forget(_ context.Context, feature, scope string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	byScope := m.byFeature[feature]
	delete(byScope, scope)
	if len(byScope) == 0 { // Names returns the keys
		delete(m.byFeature, feature)
	}
	return nil
}

// Purge implements Store.
func (m *MemoryStore) Purge(_ context.Context, features ...string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, feature := range features {
		delete(m.byFeature, feature)
	}
	return nil
}

// Names implements Store.
func (m *MemoryStore) Names(context.Context) ([]string, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return slices.AppendSeq(make([]string, 0, len(m.byFeature)), maps.Keys(m.byFeature)), nil
}

const table = "features"

// CreateTable creates the table of the DatabaseStore, features, as a migration:
//
//	{Name: "2026_01_01_000000_create_features_table", Run: feature.CreateTable}
func CreateTable(ctx context.Context) error {
	return schema.Create(ctx, table, func(t *schema.Blueprint) {
		t.ID()
		t.String("name")
		t.String("scope")
		t.Text("value")
		t.Timestamps()
		t.UniqueIndex("name", "scope")
	})
}

// DatabaseStore keeps the answers in the table features of the app's default database, on
// PostgreSQL or SQLite. Its statements join the db.Transaction of their ctx, if any, and roll
// back with it.
//
// Ask before a transaction, not inside it. The first question for a scope stores its answer,
// so another request that asks the same one waits until the transaction ends. When it rolls
// back, the answer is not stored, but the call keeps using it, also in the next attempt of
// the transaction, and the next call decides again.
type DatabaseStore struct{}

// errNoTable is a mistake in the app, which clients see as an internal error.
var errNoTable = errors.New("feature: the table features does not exist: add feature.CreateTable to the migrations and run them")

// noTable returns errNoTable for the error of a missing table, and err for others.
func noTable(err error) error {
	e, ok := errors.AsType[*db.Error](err)
	if !ok {
		return err
	}
	if e.SQLState == "42P01" {
		return errNoTable
	}
	for _, cause := range e.Unwrap() { // SQLite has no code of its own for it
		if strings.Contains(cause.Error(), "no such table: "+table) {
			return errNoTable
		}
	}
	return err
}

func defaultConnection(ctx context.Context) context.Context { return db.Connection(ctx, "") }

func one(feature, scope string) db.Builder {
	return db.Table(table).Where(db.Eq("name", feature), db.Eq("scope", scope))
}

// Get implements Store.
func (DatabaseStore) Get(ctx context.Context, features, scopes []string) (map[Pair][]byte, error) {
	if len(features) == 0 || len(scopes) == 0 {
		return map[Pair][]byte{}, nil
	}
	return find(ctx, db.And(db.In("name", features...), db.In("scope", scopes...)))
}

// getAnswers is the read of the function getAnswers.
func (DatabaseStore) getAnswers(ctx context.Context, features, scopes []string) (map[Pair][]byte, error) {
	return find(ctx, db.Or(
		db.And(db.In("name", features...), db.In("scope", scopes...)),
		db.And(db.Eq("name", pausedFeature), db.In("scope", features...)),
	))
}

func find(ctx context.Context, where db.Predicate) (map[Pair][]byte, error) {
	var rows []struct{ Name, Scope, Value string }
	if err := db.Table(table).Select("name", "scope", "value").Where(where).Get(defaultConnection(ctx), &rows); err != nil {
		return nil, noTable(err)
	}
	found := make(map[Pair][]byte, len(rows))
	for _, r := range rows {
		found[Pair{r.Name, r.Scope}] = []byte(r.Value)
	}
	return found, nil
}

const insert = `INSERT INTO ` + table + ` (name, scope, value, created_at, updated_at) VALUES ($1, $2, $3, $4, $5) ON CONFLICT (name, scope) `

// Add implements Store.
func (DatabaseStore) Add(ctx context.Context, feature, scope string, value []byte) ([]byte, error) {
	ctx = defaultConnection(ctx)
	now := core.Now(ctx)
	for range 3 {
		res, err := db.Exec(ctx, insert+`DO NOTHING`, feature, scope, string(value), now, now)
		if err != nil {
			return nil, noTable(err)
		}
		if n, err := res.RowsAffected(); err != nil || n > 0 {
			return nil, err
		}
		var earlier struct{ Value string }
		err = one(feature, scope).Select("value").First(ctx, &earlier)
		if err == nil {
			return []byte(earlier.Value), nil
		}
		if !errors.Is(err, db.ErrNotFound) {
			return nil, noTable(err)
		}
	}
	return nil, fmt.Errorf("feature: the answer of %s keeps being deleted while it is stored", feature)
}

// Set implements Store.
func (DatabaseStore) Set(ctx context.Context, feature, scope string, value []byte) error {
	now := core.Now(ctx)
	_, err := db.Exec(defaultConnection(ctx), insert+`DO UPDATE SET value = EXCLUDED.value, updated_at = EXCLUDED.updated_at`,
		feature, scope, string(value), now, now)
	return noTable(err)
}

// UpdateAll implements Store.
func (DatabaseStore) UpdateAll(ctx context.Context, feature string, value []byte) error {
	_, err := db.Table(table).Where(db.Eq("name", feature)).
		Update(defaultConnection(ctx), db.Values{"value": string(value), "updated_at": core.Now(ctx)})
	return noTable(err)
}

// Forget implements Store.
func (DatabaseStore) Forget(ctx context.Context, feature, scope string) error {
	_, err := one(feature, scope).Delete(defaultConnection(ctx))
	return noTable(err)
}

// Purge implements Store.
func (DatabaseStore) Purge(ctx context.Context, features ...string) error {
	if len(features) == 0 {
		return nil
	}
	_, err := db.Table(table).Where(db.In("name", features...)).Delete(defaultConnection(ctx))
	return noTable(err)
}

// Names implements Store.
func (DatabaseStore) Names(ctx context.Context) ([]string, error) {
	names, err := db.Pluck[string](defaultConnection(ctx), db.Table(table).Distinct(), "name")
	return names, noTable(err)
}
