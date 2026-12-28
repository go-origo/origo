package feature

import (
	"fmt"
	"reflect"
	"slices"
	"strings"
)

// Scope is implemented by a type that chooses the key its answers are stored under, which
// must never change. A model does not need it: its key is KeyOf the name of its type and its
// primary key. Add the method before renaming the type, to keep the answers:
//
//	func (u *User) FeatureScope() string { return feature.KeyOf("User", u.ID) }
type Scope interface{ FeatureScope() string }

// KeyOf returns the key of a scope from a kind that never changes and an ID, such as
// "User|42".
func KeyOf(kind string, id any) string { return fmt.Sprintf("%s|%v", kind, id) }

// Global is the scope of a feature with one answer for the whole app:
//
//	var Maintenance = feature.Define("maintenance",
//		func(context.Context, feature.Global) (bool, error) { return false, nil })
//
//	on, err := features.Maintenance.For(feature.Global{}).Active(ctx)
type Global struct{}

// The keys that no KeyOf returns.
const (
	globalKey = "__global"
	guestKey  = "__guest"
)

// FeatureScope implements Scope.
func (Global) FeatureScope() string { return globalKey }

func isGuest[S any](scope S) bool {
	v := reflect.ValueOf(scope)
	switch v.Kind() {
	case reflect.Invalid: // a nil interface
		return true
	case reflect.Pointer, reflect.Interface, reflect.Map, reflect.Slice:
		return v.IsNil()
	}
	return false
}

// keyOf returns the key of scope. id is the index of the primary key of a model.
func keyOf[S any](scope S, id []int) (string, error) {
	if isGuest(scope) {
		return guestKey, nil
	}
	if s, ok := any(scope).(Scope); ok {
		return s.FeatureScope(), nil
	}
	if s, ok := any(&scope).(Scope); ok {
		return s.FeatureScope(), nil
	}
	model := reflect.Indirect(reflect.ValueOf(scope))
	v := model.FieldByIndex(id)
	if v.IsZero() {
		return "", fmt.Errorf("feature: the %s has no primary key yet: save it before asking for its features", model.Type().Name())
	}
	return KeyOf(model.Type().Name(), v.Interface()), nil
}

var scopeT = reflect.TypeFor[Scope]()

func checkScope(t reflect.Type) error {
	if t.Implements(scopeT) || reflect.PointerTo(t).Implements(scopeT) || primaryKey(t) != nil {
		return nil
	}
	return fmt.Errorf("the scope %v is not a model with a primary key: add the method FeatureScope() string", t)
}

// primaryKey returns the index of the primary key of a model, or of a pointer to one, by the
// rules of origo/database/model: the field with db:",pk", or else ID.
func primaryKey(t reflect.Type) []int {
	if t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if t.Kind() != reflect.Struct || t.Name() == "" {
		return nil
	}
	if tagged := taggedKey(t); tagged != nil {
		return tagged
	}
	for f := range t.Fields() {
		if f.Name == "ID" && f.Tag.Get("db") != "-" {
			return f.Index
		}
	}
	return nil
}

func taggedKey(t reflect.Type) []int {
	for f := range t.Fields() {
		_, options, _ := strings.Cut(f.Tag.Get("db"), ",")
		if !f.IsExported() || options == "" {
			continue
		}
		opts := strings.Split(options, ",")
		if slices.Contains(opts, "pk") {
			return f.Index
		}
		if slices.Contains(opts, "embed") && f.Type.Kind() == reflect.Struct {
			if inner := taggedKey(f.Type); inner != nil {
				return slices.Concat(f.Index, inner)
			}
		}
	}
	return nil
}
