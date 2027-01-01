// Package feature switches features on for some users and keeps the answer: staff first, then
// one user in ten, then everybody, without a deploy. It follows the feature package of
// Laravel for Go.
//
// A flag is a package-level variable: a name, and a function that decides the first answer.
// Importing the package is all the setup:
//
//	var NewCheckout = feature.Define("new-checkout",
//		func(ctx context.Context, u *models.User) (bool, error) {
//			return u.Beta || u.ID%10 == 0, nil
//		})
//
//	on, err := features.NewCheckout.For(user).Active(ctx)
//
// The first question for a user runs the function and stores its answer. Later ones read it,
// so a user keeps the answer until Activate, Deactivate or Forget changes it:
//
//	err = features.NewCheckout.For(user).Activate(ctx)
//	err = features.NewCheckout.ForEveryone().Activate(ctx)
//
// ForEveryone changes the stored answers only. When a feature has a bug, Pause switches it
// off for everyone, also for those who have not asked yet, until Resume.
//
// Answers are read from the store once for each call of a command, which sees the same one
// until it ends. An answer may also be a value, such as the variant of an experiment: its
// zero value is inactive.
//
// Require keeps a command for those who have a feature, and All returns the answers of a user
// to a frontend.
//
// Answers live in the table features of the app's origo/database, which a migration creates
// with CreateTable. An app without a database keeps them in memory, where a restart loses
// them and each instance has its own: deploy:check warns about it, and about shows the store.
// FEATURE_STORE chooses another one: database, memory or the name of one of Config.Stores.
package feature

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"sync"
)

// Flag is a feature with an answer of type V for each scope of type S, such as a *User. Make
// it with Define.
type Flag[S, V any] struct{ def *definition[S, V] }

type definition[S, V any] struct {
	name    string
	at      string // file:line of Define
	resolve func(ctx context.Context, scope S) (V, error)
	before  func(ctx context.Context, scope S) (V, bool)
	guests  bool
	id      []int // the primary key of a model
}

var registry struct {
	sync.Mutex
	flags []Definition
}

// Define returns the flag called name. Call it for a package-level variable: every flag of
// the program belongs to every app, and New and Run fail when two have the same name.
//
// resolve decides the first answer for a scope. When it returns an error, nothing is stored
// and the next question runs it again. The scope is a model, whose answers are stored under
// its type and primary key, or a type with the method FeatureScope: see Scope. A feature is
// inactive for a nil scope, such as the user of a guest, unless the flag has ForGuests.
//
// Answers are stored as JSON under name: a new name starts without answers. One that no
// longer decodes into V, after a deploy that changes V, is decided again.
func Define[S, V any](name string, resolve func(ctx context.Context, scope S) (V, error)) Flag[S, V] {
	f := Flag[S, V]{&definition[S, V]{name: name, resolve: resolve, id: primaryKey(reflect.TypeFor[S]())}}
	if _, file, line, ok := runtime.Caller(1); ok {
		f.def.at = fmt.Sprintf("%s:%d", filepath.Base(file), line)
	}
	registry.Lock()
	defer registry.Unlock()
	registry.flags = append(registry.flags, f)
	return f
}

func defined() []Definition {
	registry.Lock()
	defer registry.Unlock()
	return slices.Clone(registry.flags)
}

// checkFlags reports the flags an app can't use.
func checkFlags(flags []Definition) error {
	var errs []error
	at := map[string]string{}
	for _, f := range flags {
		name := f.Name()
		if name == "" || name == pausedFeature {
			errs = append(errs, fmt.Errorf("the feature at %s has no name, or a reserved one", f.source()))
			continue
		}
		if first, taken := at[name]; taken {
			errs = append(errs, fmt.Errorf("two features are named %s, at %s and %s: rename one", name, first, f.source()))
			continue
		}
		at[name] = f.source()
		if err := f.check(); err != nil {
			errs = append(errs, fmt.Errorf("%s at %s: %w", name, f.source(), err))
		}
	}
	return errors.Join(errs...)
}

// Definition is a Flag of any type.
type Definition interface {
	// Name returns the name the answers are stored under.
	Name() string
	scope() reflect.Type
	source() string
	check() error
}

// DefinitionOf is a Flag for scopes of type S, with answers of any type.
type DefinitionOf[S any] interface {
	Definition
	// lookup answers without the store when it can, and otherwise returns the key to read.
	lookup(ctx context.Context, st *state, m *memo, scope S) (answer any, key string, known bool, err error)
	// settle returns the stored answer or decides one and stores it.
	settle(ctx context.Context, store Store, m *memo, scope S, pair Pair, stored []byte, found bool) (any, error)
	// off is the inactive answer.
	off() any
}

// Name returns the name the answers are stored under.
func (f Flag[S, V]) Name() string { return f.def.name }

func (f Flag[S, V]) scope() reflect.Type { return reflect.TypeFor[S]() }

func (f Flag[S, V]) source() string { return f.def.at }

func (f Flag[S, V]) check() error {
	if f.def.resolve == nil {
		return errors.New("it has no function that decides")
	}
	return checkScope(reflect.TypeFor[S]())
}

// Before makes hook answer first, on every question. When it returns true its answer counts
// and the stored one stays as it is, such as to pause a rollout. It changes f and returns it,
// for the variable that Define sets.
func (f Flag[S, V]) Before(hook func(ctx context.Context, scope S) (V, bool)) Flag[S, V] {
	f.def.before = hook
	return f
}

// ForGuests also asks the function and the Before hook about a nil scope. All guests share
// one answer. It changes f and returns it, for the variable that Define sets.
func (f Flag[S, V]) ForGuests() Flag[S, V] {
	f.def.guests = true
	return f
}

// For returns the feature for scope, such as a user or a team.
func (f Flag[S, V]) For(scope S) Scoped[S, V] { return Scoped[S, V]{f, scope} }

// Pause switches the feature off for every scope, also for one without an answer yet, on
// every instance and without a deploy, such as when it has a bug:
//
//	err := features.NewCheckout.Pause(ctx)
//
// The stored answers stay, and a change to them counts after Resume. Only an answer of the
// Before hook still comes first. A call that has already read an answer keeps it until it
// ends.
func (f Flag[S, V]) Pause(ctx context.Context) error {
	return f.pausing(ctx, func(s Store) error { return s.Set(ctx, pausedFeature, f.def.name, []byte("true")) })
}

// Resume ends a Pause: every scope has its answer again.
func (f Flag[S, V]) Resume(ctx context.Context) error {
	return f.pausing(ctx, func(s Store) error { return s.Forget(ctx, pausedFeature, f.def.name) })
}

func (f Flag[S, V]) pausing(ctx context.Context, change func(Store) error) error {
	st, err := module.From(ctx)
	if err != nil {
		return err
	}
	if err := change(st.store); err != nil {
		return failed(ctx, err)
	}
	st.memo(ctx).forgetFeature(f.def.name)
	return nil
}

// ForEveryone returns the stored answers of all the scopes, to change them together. To
// switch the feature off also for the scopes without one, use Pause.
func (f Flag[S, V]) ForEveryone() Everyone[S, V] { return Everyone[S, V]{f} }

// Scoped is a feature for one scope: see Flag.For.
type Scoped[S, V any] struct {
	flag  Flag[S, V]
	scope S
}

// Active reports whether the feature is on: its answer is true or, for other types than
// bool, not the zero value. It is false with an error.
func (s Scoped[S, V]) Active(ctx context.Context) (bool, error) {
	value, err := s.Value(ctx)
	return err == nil && !isZero(value), err
}

// Value returns the answer, or the zero value for an inactive feature.
func (s Scoped[S, V]) Value(ctx context.Context) (V, error) {
	var value V
	err := answers(ctx, []S{s.scope}, []DefinitionOf[S]{s.flag}, func(_ string, answer any) { value, _ = answer.(V) }, nil)
	return value, err
}

// Activate switches a feature of type bool on for the scope. For another type it returns an
// error: use ActivateWith.
func (s Scoped[S, V]) Activate(ctx context.Context) error {
	on, err := s.flag.on()
	if err != nil {
		return err
	}
	return s.write(ctx, on)
}

// ActivateWith makes value the answer for the scope. The zero value is an error: use
// Deactivate.
func (s Scoped[S, V]) ActivateWith(ctx context.Context, value V) error {
	if err := s.flag.activating(value); err != nil {
		return err
	}
	return s.write(ctx, value)
}

// Deactivate switches the feature off for the scope.
func (s Scoped[S, V]) Deactivate(ctx context.Context) error {
	var zero V
	return s.write(ctx, zero)
}

// Forget deletes the stored answer for the scope: the next question decides again.
func (s Scoped[S, V]) Forget(ctx context.Context) error {
	st, pair, err := s.changing(ctx)
	if err != nil {
		return err
	}
	if err := st.store.Forget(ctx, pair.Feature, pair.Scope); err != nil {
		return failed(ctx, err)
	}
	st.memo(ctx).forget(pair)
	return nil
}

func (s Scoped[S, V]) write(ctx context.Context, value V) error {
	st, pair, err := s.changing(ctx)
	if err != nil {
		return err
	}
	raw, err := encode(pair.Feature, value)
	if err != nil {
		return err
	}
	if err := st.store.Set(ctx, pair.Feature, pair.Scope, raw); err != nil {
		return failed(ctx, err)
	}
	// The next question reads it again: a transaction may roll it back.
	st.memo(ctx).forget(pair)
	return nil
}

func (s Scoped[S, V]) changing(ctx context.Context) (*state, Pair, error) {
	st, err := module.From(ctx)
	if err != nil {
		return nil, Pair{}, err
	}
	if isGuest(s.scope) && !s.flag.def.guests {
		return nil, Pair{}, fmt.Errorf("feature: %s can't change for a nil scope: add ForGuests to the flag", s.flag.Name())
	}
	key, err := keyOf(s.scope, s.flag.def.id)
	return st, Pair{s.flag.Name(), key}, err
}

// Everyone is every stored answer of a feature: see Flag.ForEveryone. A scope nobody asked
// about yet has none, so its first question still runs the function of the flag: change that
// too to finish a rollout, and use Flag.Pause to stop one.
type Everyone[S, V any] struct{ flag Flag[S, V] }

// Activate switches a feature of type bool on for every scope with a stored answer. For
// another type it returns an error: use ActivateWith.
func (e Everyone[S, V]) Activate(ctx context.Context) error {
	on, err := e.flag.on()
	if err != nil {
		return err
	}
	return e.write(ctx, on)
}

// ActivateWith makes value the answer for every scope with a stored one. The zero value is an
// error: use Deactivate.
func (e Everyone[S, V]) ActivateWith(ctx context.Context, value V) error {
	if err := e.flag.activating(value); err != nil {
		return err
	}
	return e.write(ctx, value)
}

// Deactivate switches the feature off for every scope with a stored answer. Flag.Pause
// switches it off for the others too.
func (e Everyone[S, V]) Deactivate(ctx context.Context) error {
	var zero V
	return e.write(ctx, zero)
}

func (e Everyone[S, V]) write(ctx context.Context, value V) error {
	st, err := module.From(ctx)
	if err != nil {
		return err
	}
	name := e.flag.Name()
	raw, err := encode(name, value)
	if err != nil {
		return err
	}
	if err := st.store.UpdateAll(ctx, name, raw); err != nil {
		return failed(ctx, err)
	}
	st.memo(ctx).forgetFeature(name)
	return nil
}

// All returns the answers of flags for scope by name, for a frontend. It reads the store
// once. An inactive feature is false, whatever its type:
//
//	all, err := feature.All(ctx, &in.User, features.NewCheckout, features.ButtonColor)
//	// {"new-checkout": true, "button-color": "green"}
//
// Without flags it returns those of the whole program for scopes of type S. A client then
// sees the names and answers of the internal ones too, and of each flag added later: list
// the flags unless all of them may be public.
//
// A flag whose function fails is false, and the error is logged, so the others still arrive.
//
// The flags for other types of scope, such as Global, are not in it. Flags for *User need a
// *User: pass &in.User for the input User models.User `ext:"auth"`. All returns an error
// when no flag is for S, but some are for the pointer to it or for what it points to.
func All[S any](ctx context.Context, scope S, flags ...DefinitionOf[S]) (map[string]any, error) {
	st, err := module.From(ctx)
	if err != nil {
		return nil, err
	}
	if len(flags) == 0 {
		for _, f := range st.flags {
			if f, ok := f.(DefinitionOf[S]); ok {
				flags = append(flags, f)
			}
		}
	}
	if len(flags) == 0 {
		if err := otherScope(reflect.TypeFor[S](), st.flags); err != nil {
			return nil, err
		}
	}
	all := make(map[string]any, len(flags))
	err = answers(ctx, []S{scope}, flags, func(flag string, answer any) {
		if answer == nil || reflect.ValueOf(answer).IsZero() {
			answer = false
		}
		all[flag] = answer
	}, func(flag string, err error) {
		slog.ErrorContext(ctx, "feature: All reports a feature as inactive, because its function failed", "feature", flag, "error", err)
		all[flag] = false
	})
	if err != nil {
		return nil, err
	}
	return all, nil
}

// otherScope returns an error when a flag differs from the type s only by a pointer: without
// it, All would silently report every feature as missing.
func otherScope(s reflect.Type, flags []Definition) error {
	for _, f := range flags {
		switch t := f.scope(); {
		case t == reflect.PointerTo(s):
			return fmt.Errorf("feature: All: no feature is for %v, but %s is for %v: pass a pointer", s, f.Name(), t)
		case s == reflect.PointerTo(t):
			return fmt.Errorf("feature: All: no feature is for %v, but %s is for %v: pass the value", s, f.Name(), t)
		}
	}
	return nil
}

// Load reads the answers of flags for all the scopes at once, so that asking for each of them
// in a loop does not read the store again. It decides and stores those that are missing.
//
//	err := feature.Load(ctx, teams, features.NewBilling)
//
// The DatabaseStore reads them in one statement. For F different flags and S different scopes
// it takes 2F + S + 1 bind parameters, at most 65535 on PostgreSQL and 32766 on SQLite: load
// more in parts.
func Load[S any](ctx context.Context, scopes []S, flags ...DefinitionOf[S]) error {
	return answers(ctx, scopes, flags, func(string, any) {}, nil)
}

// Purge deletes every stored answer of flags: the next question of each scope decides again.
// Without flags it deletes nothing.
//
//	func PurgeCheckout(ctx context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
//		err := feature.Purge(ctx, features.NewCheckout)
//		return core.NoOutput{}, err
//	}
func Purge(ctx context.Context, flags ...Definition) error {
	st, err := module.From(ctx)
	if err != nil || len(flags) == 0 {
		return err
	}
	names := make([]string, len(flags))
	for i, f := range flags {
		names[i] = f.Name()
	}
	if err := st.store.Purge(ctx, names...); err != nil {
		return failed(ctx, err)
	}
	m := st.memo(ctx)
	for _, name := range names {
		m.forgetFeature(name)
	}
	return nil
}

// answers calls use with the answer of each flag for each scope. It reads the store at most
// once. When the function of a flag fails it calls undecided or, if that is nil, returns the
// error.
func answers[S any](ctx context.Context, scopes []S, flags []DefinitionOf[S], use func(flag string, answer any), undecided func(flag string, err error)) error {
	st, err := module.From(ctx)
	if err != nil {
		return err
	}
	type question struct {
		flag  DefinitionOf[S]
		scope S
		pair  Pair
	}
	var (
		open        []question
		names, keys []string
		m           = st.memo(ctx)
	)
	for _, f := range flags {
		for _, scope := range scopes {
			answer, key, known, err := f.lookup(ctx, st, m, scope)
			if err != nil {
				return err
			}
			if known {
				use(f.Name(), answer)
				continue
			}
			open = append(open, question{f, scope, Pair{f.Name(), key}})
			if len(names) == 0 || names[len(names)-1] != f.Name() {
				names = append(names, f.Name())
			}
			if len(keys) == 0 || keys[len(keys)-1] != key {
				keys = append(keys, key)
			}
		}
	}
	if len(open) == 0 {
		return nil
	}
	slices.Sort(names)
	slices.Sort(keys)
	store := st.store
	stored, err := getAnswers(ctx, store, slices.Compact(names), slices.Compact(keys))
	if err != nil {
		return failed(ctx, err)
	}
	for _, q := range open {
		if _, paused := stored[Pair{pausedFeature, q.pair.Feature}]; paused {
			use(q.pair.Feature, m.publish(q.pair, q.flag.off()))
			continue
		}
		raw, found := stored[q.pair]
		answer, err := q.flag.settle(ctx, store, m, q.scope, q.pair, raw, found)
		if u, ok := errors.AsType[*undecidedError](err); ok && undecided != nil && ctx.Err() == nil {
			undecided(q.pair.Feature, u)
			continue
		}
		if err != nil {
			return err
		}
		use(q.flag.Name(), answer)
	}
	return nil
}

// getAnswers returns the answers of features for scopes, and which features are paused, in one
// read. Store.Get would also look for an answer of each feature for the name of every other
// one, so the stores of this package have a read of their own. It asks for their types, not
// for a method, which a store that embeds one of them and replaces its Get would have too.
func getAnswers(ctx context.Context, store Store, features, scopes []string) (map[Pair][]byte, error) {
	switch s := store.(type) {
	case *MemoryStore:
		return s.getAnswers(features, scopes), nil
	case DatabaseStore:
		return s.getAnswers(ctx, features, scopes)
	case *DatabaseStore:
		return s.getAnswers(ctx, features, scopes)
	}
	names, keys := append([]string{pausedFeature}, features...), slices.Concat(scopes, features)
	slices.Sort(names)
	slices.Sort(keys)
	return store.Get(ctx, names, slices.Compact(keys))
}

func (f Flag[S, V]) lookup(ctx context.Context, st *state, m *memo, scope S) (answer any, key string, known bool, err error) {
	if answer, ok := st.fake.Answer(f.def.name); ok {
		return answer, "", true, nil
	}
	if !f.def.guests && isGuest(scope) {
		var zero V
		return zero, "", true, nil
	}
	if f.def.before != nil {
		if value, ok := f.def.before(ctx, scope); ok {
			return value, "", true, nil
		}
	}
	if key, err = keyOf(scope, f.def.id); err != nil {
		return nil, "", false, err
	}
	answer, known = m.get(Pair{f.def.name, key})
	return answer, key, known, nil
}

func (f Flag[S, V]) settle(ctx context.Context, store Store, m *memo, scope S, pair Pair, stored []byte, found bool) (any, error) {
	if answer, ok := m.get(pair); ok { // the scope is twice in the list
		return answer, nil
	}
	if found {
		if value, ok := decode[V](stored); ok {
			return m.publish(pair, value), nil
		}
	}
	value, err := f.def.resolve(ctx, scope)
	if err != nil {
		return nil, &undecidedError{pair.Feature, err}
	}
	raw, err := encode(pair.Feature, value)
	if err != nil {
		return nil, err
	}
	if !found {
		earlier, err := store.Add(ctx, pair.Feature, pair.Scope, raw)
		if err != nil {
			return nil, failed(ctx, err)
		}
		if earlier == nil {
			return m.publish(pair, value), nil
		}
		if winner, ok := decode[V](earlier); ok {
			return m.publish(pair, winner), nil
		}
	}
	slog.WarnContext(ctx, "feature: a stored answer does not fit the type of the feature and was decided again", "feature", pair.Feature)
	if err := store.Set(ctx, pair.Feature, pair.Scope, raw); err != nil {
		return nil, failed(ctx, err)
	}
	return m.publish(pair, value), nil
}

func (f Flag[S, V]) off() any {
	var zero V
	return zero
}

// undecidedError is the error of the function of a flag.
type undecidedError struct {
	flag  string
	cause error
}

func (e *undecidedError) Error() string { return "feature: decide " + e.flag + ": " + e.cause.Error() }
func (e *undecidedError) Unwrap() error { return e.cause }

// on returns true for a feature of type bool.
func (f Flag[S, V]) on() (V, error) {
	var value V
	v := reflect.ValueOf(&value).Elem()
	if v.Kind() != reflect.Bool {
		return value, fmt.Errorf("feature: %s is a %v, not a bool: call ActivateWith", f.def.name, v.Type())
	}
	v.SetBool(true)
	return value, nil
}

func (f Flag[S, V]) activating(value V) error {
	if isZero(value) {
		return fmt.Errorf("feature: %s can't be active with the zero value: call Deactivate", f.def.name)
	}
	return nil
}

func isZero[V any](value V) bool { return reflect.ValueOf(&value).Elem().IsZero() }

// memo holds the answers one call read or decided.
type memo struct {
	mu      sync.Mutex
	answers map[Pair]any
}

func (m *memo) get(pair Pair) (any, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	answer, ok := m.answers[pair]
	return answer, ok
}

// publish keeps answer unless another goroutine of the call got there first, and returns the
// one it keeps.
func (m *memo) publish(pair Pair, answer any) any {
	m.mu.Lock()
	defer m.mu.Unlock()
	if earlier, ok := m.answers[pair]; ok {
		return earlier
	}
	if m.answers == nil {
		m.answers = map[Pair]any{}
	}
	m.answers[pair] = answer
	return answer
}

func (m *memo) forget(pair Pair) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.answers, pair)
}

func (m *memo) forgetFeature(name string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for pair := range m.answers {
		if pair.Feature == name {
			delete(m.answers, pair)
		}
	}
}
