package gowuwu

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"github.com/gowuwu/gowuwu/internal/channel"
)

// Category says what kind of error this is. It has no numbers: each channel has its own.
type Category string

const (
	CategoryInvalid         Category = "invalid"
	CategoryUnauthenticated Category = "unauthenticated"
	CategoryForbidden       Category = "forbidden"
	CategoryNotFound        Category = "not_found"
	CategoryConflict        Category = "conflict"
	CategoryLimited         Category = "limited"
	CategoryUnavailable     Category = "unavailable"
	CategoryTimeout         Category = "timeout"
	CategoryInternal        Category = "internal" // only for errors that clients can't see
)

// Failure is an error that clients can see. It embeds one of the types below, and T is its
// own type: the code and the message come from its name.
//
//	type TodoNotFound struct{ gowuwu.NotFound[TodoNotFound] }
type Failure interface {
	error
	failure() (Category, reflect.Type)
}

type (
	Invalid[T any]         struct{}
	Unauthenticated[T any] struct{}
	Forbidden[T any]       struct{}
	NotFound[T any]        struct{}
	Conflict[T any]        struct{}
	Limited[T any]         struct{}
	Unavailable[T any]     struct{}
	Timeout[T any]         struct{}
)

func (Invalid[T]) Error() string         { return textOf[T]() }
func (Unauthenticated[T]) Error() string { return textOf[T]() }
func (Forbidden[T]) Error() string       { return textOf[T]() }
func (NotFound[T]) Error() string        { return textOf[T]() }
func (Conflict[T]) Error() string        { return textOf[T]() }
func (Limited[T]) Error() string         { return textOf[T]() }
func (Unavailable[T]) Error() string     { return textOf[T]() }
func (Timeout[T]) Error() string         { return textOf[T]() }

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

// ---- signatures

// Result is the same as error, but its type says which errors a function returns.
type Result[L failures] interface{ error }

type failures interface{ list() []Failure }

// Err is for one error, Err2 for two, and so on. NoErrors is for none.
type (
	NoErrors                             = Result[list0]
	Err[A Failure]                       = Result[list1[A]]
	Err2[A, B Failure]                   = Result[list2[A, B]]
	Err3[A, B, C Failure]                = Result[list3[A, B, C]]
	Err4[A, B, C, D Failure]             = Result[list4[A, B, C, D]]
	Err5[A, B, C, D, E Failure]          = Result[list5[A, B, C, D, E]]
	Err6[A, B, C, D, E, F Failure]       = Result[list6[A, B, C, D, E, F]]
	Err7[A, B, C, D, E, F, G Failure]    = Result[list7[A, B, C, D, E, F, G]]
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

// ---- what channels see

// Error is what a channel can show.
type Error struct {
	Category Category
	Code     string
	Message  string
	Fields   []FieldError      // for an input that isn't valid
	Tag      reflect.StructTag // beside the embedded category, such as http:"status=402"
	Data     Failure           // the error itself, or nil
	builtin  bool              // made by gowuwu, so it needs no signature
}

type FieldError struct {
	Field   string `json:"field"`
	Message string `json:"message"`
}

func (e *Error) Error() string {
	s := e.Message
	for _, f := range e.Fields {
		s += "\n  " + f.Field + " " + f.Message
	}
	return s
}

func badInput(fields ...FieldError) *Error {
	return &Error{Category: CategoryInvalid, Code: "invalid_input", Message: "the input is not valid", Fields: fields, builtin: true}
}

// Internal is all that a client sees of any other error.
var Internal = &Error{Category: CategoryInternal, Code: "internal", Message: "internal error"}

type errorType struct {
	code, message string
	tag           reflect.StructTag
	body          []Field // with a json name
	headers       []Field // with the tag of a channel
	err           error
}

var errorTypes cache[*errorType]

// errorInfo reads a type once.
func errorInfo(t reflect.Type) *errorType { return errorTypes.get(t, readErrorType) }

var (
	codeRule = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)
	pkgPath  = reflect.TypeFor[Error]().PkgPath()
)

func readErrorType(t reflect.Type) *errorType {
	name, _, _ := strings.Cut(t.Name(), "[")
	e := &errorType{message: strings.Join(words(name), " ")}
	e.code = strings.ReplaceAll(e.message, " ", "_")
	if t.Kind() != reflect.Struct {
		e.err = fmt.Errorf("the error %v must be a struct", t)
		return e
	}
	for f := range t.Fields() {
		if f.Anonymous && f.Type.PkgPath() == pkgPath {
			e.tag = f.Tag
			if v := f.Tag.Get("code"); v != "" {
				e.code = v
			}
			if v := f.Tag.Get("message"); v != "" {
				e.message = v
			}
			e.err = errors.Join(e.err, wrapField(t, f, channel.Check(f.Tag, channel.ErrorStatus)))
			continue
		}
		if !f.IsExported() {
			continue
		}
		e.err = errors.Join(e.err, wrapField(t, f, channel.Check(f.Tag, channel.Error)))
		jsonName, _, _ := strings.Cut(f.Tag.Get("json"), ",")
		x := Field{Name: jsonName, Type: f.Type, Tag: f.Tag, index: f.Index}
		switch {
		case channel.Tagged(f.Tag) && jsonName == "":
			e.headers = append(e.headers, x)
		case !channel.Tagged(f.Tag) && jsonName != "":
			if jsonName != "-" {
				e.body = append(e.body, x)
			}
		default:
			e.err = errors.Join(e.err, fmt.Errorf("%v.%s needs either json or the tag of a channel", t, f.Name))
		}
	}
	if !codeRule.MatchString(e.code) {
		e.err = errors.Join(e.err, fmt.Errorf("%v has the code %q: use only a-z, 0-9 and _", t, e.code))
	}
	return e
}

func wrapField(t reflect.Type, f reflect.StructField, err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("%v.%s: %w", t, f.Name, err)
}

// words turns TodoNotFound into todo, not and found.
func words(name string) (out []string) {
	r := []rune(name)
	start := 0
	for i := 1; i <= len(r); i++ {
		if i == len(r) || unicode.IsUpper(r[i]) && (!unicode.IsUpper(r[i-1]) || i+1 < len(r) && unicode.IsLower(r[i+1])) {
			out = append(out, strings.ToLower(string(r[start:i])))
			start = i
		}
	}
	return out
}

// declare checks an error of a signature.
func declare(f Failure) (*Error, error) {
	t := reflect.TypeOf(f)
	if t == nil || t.Kind() != reflect.Struct {
		return nil, fmt.Errorf("the error %v must be a struct, not a pointer or an interface", t)
	}
	category, self := f.failure()
	if self != t {
		return nil, fmt.Errorf("%v embeds an error made for %v: write [%s]", t, self, t.Name())
	}
	info := errorInfo(t)
	return &Error{Category: category, Code: info.code, Message: info.message, Tag: info.tag, Data: f}, info.err
}

// public is what a channel gets. An undeclared error is only in the log.
func (c *Info) public(ctx context.Context, err error) error {
	if bad, ok := errors.AsType[*Error](err); ok && bad.builtin {
		return bad
	}
	if bad, ok := errors.AsType[*readError](err); ok {
		return bad.error
	}
	if f, ok := errors.AsType[Failure](err); ok {
		t := reflect.TypeOf(f)
		declared := c.For(Current(ctx).Channel).Errors
		i := slices.IndexFunc(declared, func(d *Error) bool { return reflect.TypeOf(d.Data) == t })
		if i >= 0 {
			e := *declared[i]
			e.Message, e.Data = f.Error(), f
			return &e
		}
		err = fmt.Errorf("%v isn't in the signature of the command, or of its middleware and resolvers: %w", t, err)
	}
	slog.ErrorContext(ctx, "command failed", "command", c.String(), "channel", Current(ctx).Channel, "error", err)
	return Internal
}

// readError is an error of the channel itself, such as a body that is too large.
type readError struct{ error }

// Body lists the fields that go in the reply, and Headers the ones with the tag of a channel.
func (e *Error) Body() []Field {
	if e.Data == nil {
		return nil
	}
	return errorInfo(reflect.TypeOf(e.Data)).body
}

func (e *Error) Headers() []Field {
	if e.Data == nil {
		return nil
	}
	return errorInfo(reflect.TypeOf(e.Data)).headers
}

// Value is one of those fields.
func (e *Error) Value(f Field) reflect.Value { return reflect.ValueOf(e.Data).FieldByIndex(f.index) }

// WriteBody writes the fields of Body inside an open JSON object.
func (e *Error) WriteBody(enc *jsontext.Encoder) error {
	for _, f := range e.Body() {
		if err := enc.WriteToken(jsontext.String(f.Name)); err != nil {
			return err
		}
		if err := json.MarshalEncode(enc, e.Value(f).Interface()); err != nil {
			return err
		}
	}
	return nil
}
