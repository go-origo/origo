package core

import (
	"errors"
	"reflect"
	"strings"

	"github.com/go-origo/origo/internal/channel"
)

// Category says what kind of error this is. It has no numbers: each channel has its own.
type Category string

const (
	// CategoryInvalid identifies invalid input.
	CategoryInvalid Category = "invalid"
	// CategoryUnauthenticated identifies missing or invalid authentication.
	CategoryUnauthenticated Category = "unauthenticated"
	// CategoryForbidden identifies a denied operation.
	CategoryForbidden Category = "forbidden"
	// CategoryNotFound identifies a missing resource.
	CategoryNotFound Category = "not_found"
	// CategoryConflict identifies a conflict with current state.
	CategoryConflict Category = "conflict"
	// CategoryLimited identifies a resource or rate limit.
	CategoryLimited Category = "limited"
	// CategoryUnavailable identifies an unavailable service.
	CategoryUnavailable Category = "unavailable"
	// CategoryTimeout identifies an operation that timed out.
	CategoryTimeout Category = "timeout"
	// CategoryInternal identifies an unexpected failure.
	CategoryInternal Category = "internal" // only for errors that clients can't see
)

// Failure is an error that clients can see. It embeds one of the types below, or ErrOf for
// a user-defined kind, and T is its own type: the code and the message come from its name.
//
//	type TodoNotFound struct{ core.NotFound[TodoNotFound] }
type Failure interface {
	error
	failure() (Category, reflect.Type)
}

type (
	// Invalid is embedded by a failure for invalid input.
	Invalid[T any] struct{}
	// Unauthenticated is embedded by a failure for missing or invalid authentication.
	Unauthenticated[T any] struct{}
	// Forbidden is embedded by a failure for a denied operation.
	Forbidden[T any] struct{}
	// NotFound is embedded by a failure for a missing resource.
	NotFound[T any] struct{}
	// Conflict is embedded by a failure for a conflict with current state.
	Conflict[T any] struct{}
	// Limited is embedded by a failure for a resource or rate limit.
	Limited[T any] struct{}
	// Unavailable is embedded by a failure for an unavailable service.
	Unavailable[T any] struct{}
	// Timeout is embedded by a failure for an operation that timed out.
	Timeout[T any] struct{}
)

// Error returns the default message for T.
func (Invalid[T]) Error() string { return textOf[T]() }

// Error returns the default message for T.
func (Unauthenticated[T]) Error() string { return textOf[T]() }

// Error returns the default message for T.
func (Forbidden[T]) Error() string { return textOf[T]() }

// Error returns the default message for T.
func (NotFound[T]) Error() string { return textOf[T]() }

// Error returns the default message for T.
func (Conflict[T]) Error() string { return textOf[T]() }

// Error returns the default message for T.
func (Limited[T]) Error() string { return textOf[T]() }

// Error returns the default message for T.
func (Unavailable[T]) Error() string { return textOf[T]() }

// Error returns the default message for T.
func (Timeout[T]) Error() string { return textOf[T]() }

func (Invalid[T]) failure() (Category, reflect.Type) { return CategoryInvalid, reflect.TypeFor[T]() }
func (Unauthenticated[T]) failure() (Category, reflect.Type) {
	return CategoryUnauthenticated, reflect.TypeFor[T]()
}
func (Forbidden[T]) failure() (Category, reflect.Type) {
	return CategoryForbidden, reflect.TypeFor[T]()
}
func (NotFound[T]) failure() (Category, reflect.Type) { return CategoryNotFound, reflect.TypeFor[T]() }
func (Conflict[T]) failure() (Category, reflect.Type) { return CategoryConflict, reflect.TypeFor[T]() }
func (Limited[T]) failure() (Category, reflect.Type)  { return CategoryLimited, reflect.TypeFor[T]() }
func (Unavailable[T]) failure() (Category, reflect.Type) {
	return CategoryUnavailable, reflect.TypeFor[T]()
}
func (Timeout[T]) failure() (Category, reflect.Type) { return CategoryTimeout, reflect.TypeFor[T]() }

func textOf[T any]() string { return errorInfo(reflect.TypeFor[T]()).message }

// Result is the same as error, but its type says which errors a function returns.
type Result[L Failures] interface{ error }

// Failures is the list of errors that a Result declares, such as that of Err[EmailTaken]. An
// extension names it in a method that takes a command function or a middleware:
//
//	func (x *Ext[S]) WithTenant[I any, L core.Failures](m func(context.Context, I, core.Next) core.Result[L]) *S
type Failures interface{ list() []Failure }

// Failures is the constraint of L in Result[L], for a package whose functions take commands.
type Failures = failures

type (
	// NoErrors declares no public failures.
	NoErrors = Result[list0]
	// Err declares one public failure.
	Err[A Failure] = Result[list1[A]]
	// Err2 declares 2 public failures.
	Err2[A, B Failure] = Result[list2[A, B]]
	// Err3 declares 3 public failures.
	Err3[A, B, C Failure] = Result[list3[A, B, C]]
	// Err4 declares 4 public failures.
	Err4[A, B, C, D Failure] = Result[list4[A, B, C, D]]
	// Err5 declares 5 public failures.
	Err5[A, B, C, D, E Failure] = Result[list5[A, B, C, D, E]]
	// Err6 declares 6 public failures.
	Err6[A, B, C, D, E, F Failure] = Result[list6[A, B, C, D, E, F]]
	// Err7 declares 7 public failures.
	Err7[A, B, C, D, E, F, G Failure] = Result[list7[A, B, C, D, E, F, G]]
	// Err8 declares 8 public failures.
	Err8[A, B, C, D, E, F, G, H Failure] = Result[list8[A, B, C, D, E, F, G, H]]
)

type (
	list0                                 struct{}
	list1[A Failure]                      struct{}
	list2[A, B Failure]                   struct{}
	list3[A, B, C Failure]                struct{}
	list4[A, B, C, D Failure]             struct{}
	list5[A, B, C, D, E Failure]          struct{}
	list6[A, B, C, D, E, F Failure]       struct{}
	list7[A, B, C, D, E, F, G Failure]    struct{}
	list8[A, B, C, D, E, F, G, H Failure] struct{}
)

func zero[F Failure]() (f F) { return }

func (list0) list() []Failure       { return nil }
func (list1[A]) list() []Failure    { return []Failure{zero[A]()} }
func (list2[A, B]) list() []Failure { return []Failure{zero[A](), zero[B]()} }
func (list3[A, B, C]) list() []Failure {
	return append(list2[A, B]{}.list(), zero[C]())
}
func (list4[A, B, C, D]) list() []Failure {
	return append(list3[A, B, C]{}.list(), zero[D]())
}
func (list5[A, B, C, D, E]) list() []Failure {
	return append(list4[A, B, C, D]{}.list(), zero[E]())
}
func (list6[A, B, C, D, E, F]) list() []Failure {
	return append(list5[A, B, C, D, E]{}.list(), zero[F]())
}
func (list7[A, B, C, D, E, F, G]) list() []Failure {
	return append(list6[A, B, C, D, E, F]{}.list(), zero[G]())
}
func (list8[A, B, C, D, E, F, G, H]) list() []Failure {
	return append(list7[A, B, C, D, E, F, G]{}.list(), zero[H]())
}

// Error is what a channel can show.
type Error struct {
	Category     Category
	Code         string
	Message      string
	Fields       []FieldError      // for an input that isn't valid
	Tag          reflect.StructTag // beside the embedded category, such as http:"status=402"
	Data         Failure           // the error itself, or nil
	builtin      bool
	defaultError bool
	kind         *ErrKind // for a user-defined kind
	origin       *Info
	typ          *errorType
	answer       string
}

// FieldError describes an invalid input field.
type FieldError struct {
	Field   string `json:"field"`
	Message string `json:"message"`
}

// Error returns the field name and its validation message.
func (e FieldError) Error() string { return e.Field + ": " + e.Message }

// Error returns the public message, including any field errors.
func (e *Error) Error() string {
	if e == nil {
		return "<nil>"
	}
	var message strings.Builder
	message.WriteString(e.Message)
	for _, field := range e.Fields {
		message.WriteString("\n  ")
		message.WriteString(field.Error())
	}
	return message.String()
}

// ValidationErrors reports invalid input when fields are present.
func ValidationErrors(fields ...FieldError) error {
	return validationErrors(nil, fields...)
}

func validationErrors(origin *Info, fields ...FieldError) error {
	if len(fields) == 0 {
		return nil
	}
	err := ChannelError(channel.Key{}, CategoryInvalid, "invalid_input", "the input is not valid", fields...)
	err.origin = origin
	return err
}

// ChannelError creates a public error for a first-party channel.
func ChannelError(_ channel.Key, cat Category, code, message string, fields ...FieldError) *Error {
	return &Error{Category: cat, Code: code, Message: message, Fields: fields, builtin: true}
}

// AnswerError is ChannelError for a step the client expects, such as the second one of a
// login: HTTP answers it with status 200 and json instead of a problem.
func AnswerError(k channel.Key, cat Category, code, message, json string) *Error {
	err := ChannelError(k, cat, code, message)
	err.answer = json
	return err
}

// Answer returns the json of AnswerError, or "".
func (e *Error) Answer(channel.Key) string { return e.answer }

// Internal is the public representation of an unexpected failure.
var Internal = ChannelError(channel.Key{}, CategoryInternal, "internal", "internal error")

// ExitCode maps an error category to a process exit status.
func ExitCode(err error) int {
	if err == nil {
		return 0
	}
	category, kind := kindOf(err)
	if kind.Exit != 0 {
		return kind.Exit
	}
	if n, ok := builtinExit[category]; ok {
		return n
	}
	return 1
}

// kindOf returns the built-in category of the error clients can see in err, and its
// user-defined kind if it has one. Both are empty for any other error.
func kindOf(err error) (category Category, kind ErrKind) {
	if e, ok := errors.AsType[*Error](err); ok && e != nil {
		category = e.Base()
		kind, _ = e.Kind()
	} else if f, ok := errors.AsType[Failure](err); ok && !isNil(f) {
		if k, ok := f.(kinded); ok {
			kind = k.errKind()
			category = kind.Base
		} else {
			category, _ = f.failure()
		}
	}
	return category, kind
}
