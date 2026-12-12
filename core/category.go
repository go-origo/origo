package core

import (
	"fmt"
	"reflect"
)

// CategorySpec describes a custom error category. Base is the built-in category it
// refines: every channel and client that doesn't know the custom category falls back
// on Base for whatever the spec leaves out, so each failure still has a defined
// mapping on every channel.
type CategorySpec struct {
	// Name is the category clients see: a-z, 0-9 and _, starting with a letter,
	// and not a built-in category.
	Name Category
	// Base is one of the built-in categories clients can see (not CategoryInternal).
	Base Category
	// HTTP is the response status, 400 to 599. Zero uses Base's status. An
	// http:"status=..." tag on the embedded field still wins.
	HTTP int
	// Exit is the CLI exit code, 10 to 125. Zero uses Base's code.
	Exit int
}

// CategoryDef is a failure in a custom category: its Category method, called on the
// zero value, returns the spec.
type CategoryDef interface {
	Category() CategorySpec
}

// Custom is embedded by a failure in a custom category, as the built-in types are.
// The failure says which category with a Category method; failures in the same
// category share one spec:
//
//	var PaymentRequired = core.CategorySpec{Name: "payment_required", Base: core.CategoryForbidden, HTTP: 402}
//
//	type NoCredit struct{ core.Custom[NoCredit] }
//
//	func (NoCredit) Category() core.CategorySpec { return PaymentRequired }
type Custom[T CategoryDef] struct{}

// Error returns the default message for T.
func (Custom[T]) Error() string { return textOf[T]() }

func (Custom[T]) failure() (Category, reflect.Type) {
	var t T
	return t.Category().Name, reflect.TypeFor[T]()
}

func (Custom[T]) categorySpec() CategorySpec {
	var t T
	return t.Category()
}

type customCategory interface{ categorySpec() CategorySpec }

// Base returns the built-in category of e: Category itself, or the Base of a custom
// category. Channels map Base where the custom category sets nothing.
func (e *Error) Base() Category {
	if e.spec != nil {
		return e.spec.Base
	}
	return e.Category
}

// CustomCategory returns the spec of e's custom category, if it has one.
func (e *Error) CustomCategory() (CategorySpec, bool) {
	if e.spec == nil {
		return CategorySpec{}, false
	}
	return *e.spec, true
}

var builtinExit = map[Category]int{
	CategoryInvalid: 2, CategoryUnauthenticated: 3, CategoryForbidden: 4, CategoryNotFound: 5,
	CategoryConflict: 6, CategoryLimited: 7, CategoryUnavailable: 8, CategoryTimeout: 9,
}

func (s CategorySpec) check() error {
	switch {
	case !isErrorCode(string(s.Name)):
		return fmt.Errorf("custom category %q: use a-z, 0-9 and _, starting with a letter", s.Name)
	case s.Name == CategoryInternal || builtinExit[s.Name] != 0:
		return fmt.Errorf("custom category %q is a built-in category", s.Name)
	case builtinExit[s.Base] == 0:
		return fmt.Errorf("custom category %q: Base %q must be a built-in category other than internal", s.Name, s.Base)
	case s.HTTP != 0 && (s.HTTP < 400 || s.HTTP > 599):
		return fmt.Errorf("custom category %q: HTTP %d must be 400 to 599", s.Name, s.HTTP)
	case s.Exit != 0 && (s.Exit < 10 || s.Exit > 125):
		return fmt.Errorf("custom category %q: Exit %d must be 10 to 125", s.Name, s.Exit)
	}
	return nil
}
