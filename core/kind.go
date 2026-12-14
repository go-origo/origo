package core

import (
	"fmt"
	"reflect"
)

// ErrKind describes a user-defined error category. The 8 built-in categories stay
// Category values; a kind refines one of them, its Base: every channel and client that
// doesn't know the kind falls back on Base for whatever the kind leaves out, so each
// failure still has a defined mapping on every channel.
type ErrKind struct {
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

// KindDef is a failure of a user-defined kind: its Kind method, called on the zero
// value, returns the kind.
type KindDef interface {
	Kind() ErrKind
}

// ErrOf is embedded by a failure of a user-defined kind, as the built-in category
// types are. The failure names its kind with a Kind method; failures of the same kind
// share one ErrKind:
//
//	var PaymentRequired = core.ErrKind{Name: "payment_required", Base: core.CategoryForbidden, HTTP: 402}
//
//	type NoCredit struct{ core.ErrOf[NoCredit] }
//
//	func (NoCredit) Kind() core.ErrKind { return PaymentRequired }
type ErrOf[T KindDef] struct{}

// Error returns the default message for T.
func (ErrOf[T]) Error() string { return textOf[T]() }

func (ErrOf[T]) failure() (Category, reflect.Type) {
	var t T
	return t.Kind().Name, reflect.TypeFor[T]()
}

func (ErrOf[T]) errKind() ErrKind {
	var t T
	return t.Kind()
}

type kinded interface{ errKind() ErrKind }

// Base returns the built-in category of e: Category itself, or the Base of its kind.
// Channels map Base where the kind sets nothing.
func (e *Error) Base() Category {
	if e.kind != nil {
		return e.kind.Base
	}
	return e.Category
}

// Kind returns e's user-defined kind, if it has one.
func (e *Error) Kind() (ErrKind, bool) {
	if e.kind == nil {
		return ErrKind{}, false
	}
	return *e.kind, true
}

var builtinExit = map[Category]int{
	CategoryInvalid: 2, CategoryUnauthenticated: 3, CategoryForbidden: 4, CategoryNotFound: 5,
	CategoryConflict: 6, CategoryLimited: 7, CategoryUnavailable: 8, CategoryTimeout: 9,
}

func (k ErrKind) check() error {
	switch {
	case !isErrorCode(string(k.Name)):
		return fmt.Errorf("error kind %q: use a-z, 0-9 and _, starting with a letter", k.Name)
	case k.Name == CategoryInternal || builtinExit[k.Name] != 0:
		return fmt.Errorf("error kind %q is a built-in category", k.Name)
	case builtinExit[k.Base] == 0:
		return fmt.Errorf("error kind %q: Base %q must be a built-in category other than internal", k.Name, k.Base)
	case k.HTTP != 0 && (k.HTTP < 400 || k.HTTP > 599):
		return fmt.Errorf("error kind %q: HTTP %d must be 400 to 599", k.Name, k.HTTP)
	case k.Exit != 0 && (k.Exit < 10 || k.Exit > 125):
		return fmt.Errorf("error kind %q: Exit %d must be 10 to 125", k.Name, k.Exit)
	}
	return nil
}
