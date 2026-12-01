package gowuwu

import (
	"fmt"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/gowuwu/gowuwu/internal/channel"
)

// Failure is an error made with Fail, or with one of its shortcuts.
type Failure interface {
	error
	failure() *Error
}

// Fail turns a struct into an error that clients can see. T is the struct itself, as in App.
// The code and the message come from its name. The tags code and message can replace them, and
// Error can replace the message. Only Fail has the tag status: the shortcuts have their own.
//
//	type NoCredit struct {
//		gowuwu.Fail[NoCredit] `status:"402"`
//	}
type Fail[T any] struct{}

func (Fail[T]) Error() string    { return describeError[T](0).Message }
func (Fail[T]) failure() *Error  { return describeError[T](0) }
func (e *Error) failure() *Error { return e }

// Invalid is Fail with the status 400.
type Invalid[T any] struct{ Fail[T] }

func (Invalid[T]) failure() *Error { return describeError[T](400) }

// Unauthenticated is Fail with the status 401.
type Unauthenticated[T any] struct{ Fail[T] }

func (Unauthenticated[T]) failure() *Error { return describeError[T](401) }

// Forbidden is Fail with the status 403.
type Forbidden[T any] struct{ Fail[T] }

func (Forbidden[T]) failure() *Error { return describeError[T](403) }

// NotFound is Fail with the status 404.
type NotFound[T any] struct{ Fail[T] }

func (NotFound[T]) failure() *Error { return describeError[T](404) }

// Conflict is Fail with the status 409.
type Conflict[T any] struct{ Fail[T] }

func (Conflict[T]) failure() *Error { return describeError[T](409) }

// Limited is Fail with the status 429.
type Limited[T any] struct{ Fail[T] }

func (Limited[T]) failure() *Error { return describeError[T](429) }

// Unavailable is Fail with the status 503.
type Unavailable[T any] struct{ Fail[T] }

func (Unavailable[T]) failure() *Error { return describeError[T](503) }

// Timeout is Fail with the status 504.
type Timeout[T any] struct{ Fail[T] }

func (Timeout[T]) failure() *Error { return describeError[T](504) }

// Result is the same as error, but its type says which errors a command returns.
type Result[L failures] interface{ error }

type failures interface{ failures() []Failure }

// Err is for a command with one error of its own, Err2 with two, and so on.
type (
	Err[A Failure]                       = Result[list1[A]]
	Err2[A, B Failure]                   = Result[list2[A, B]]
	Err3[A, B, C Failure]                = Result[list3[A, B, C]]
	Err4[A, B, C, D Failure]             = Result[list4[A, B, C, D]]
	Err5[A, B, C, D, E Failure]          = Result[list5[A, B, C, D, E]]
	Err6[A, B, C, D, E, F Failure]       = Result[list6[A, B, C, D, E, F]]
	Err7[A, B, C, D, E, F, G Failure]    = Result[list7[A, B, C, D, E, F, G]]
	Err8[A, B, C, D, E, F, G, H Failure] = Result[list8[A, B, C, D, E, F, G, H]]

	// NoErrors is for commands without errors of their own.
	NoErrors = Result[noErrors]
)

type noErrors struct{}

func (noErrors) failures() []Failure { return nil }

func zero[F Failure]() (f F) { return }

type list1[A Failure] struct{}

func (list1[A]) failures() []Failure { return []Failure{zero[A]()} }

type list2[A, B Failure] struct{}

func (list2[A, B]) failures() []Failure { return []Failure{zero[A](), zero[B]()} }

type list3[A, B, C Failure] struct{}

func (list3[A, B, C]) failures() []Failure { return []Failure{zero[A](), zero[B](), zero[C]()} }

type list4[A, B, C, D Failure] struct{}

func (list4[A, B, C, D]) failures() []Failure {
	return []Failure{zero[A](), zero[B](), zero[C](), zero[D]()}
}

type list5[A, B, C, D, E Failure] struct{}

func (list5[A, B, C, D, E]) failures() []Failure {
	return []Failure{zero[A](), zero[B](), zero[C](), zero[D](), zero[E]()}
}

type list6[A, B, C, D, E, F Failure] struct{}

func (list6[A, B, C, D, E, F]) failures() []Failure {
	return []Failure{zero[A](), zero[B](), zero[C](), zero[D](), zero[E](), zero[F]()}
}

type list7[A, B, C, D, E, F, G Failure] struct{}

func (list7[A, B, C, D, E, F, G]) failures() []Failure {
	return []Failure{zero[A](), zero[B](), zero[C](), zero[D](), zero[E](), zero[F](), zero[G]()}
}

type list8[A, B, C, D, E, F, G, H Failure] struct{}

func (list8[A, B, C, D, E, F, G, H]) failures() []Failure {
	return []Failure{zero[A](), zero[B](), zero[C](), zero[D](), zero[E](), zero[F](), zero[G](), zero[H]()}
}

// ---- reading them -----------------------------------------------------------

func describeError[T any](status int) *Error {
	t := reflect.TypeFor[T]()
	e := &Error{Status: status, kind: t}
	name, _, _ := strings.Cut(t.Name(), "[")
	e.Message = strings.Join(words(name), " ")
	e.Code = strings.ReplaceAll(e.Message, " ", "_")
	if t.Kind() != reflect.Struct {
		return e
	}
	for f := range t.Fields() {
		if !f.Anonymous || f.Type.PkgPath() != pkgPath {
			continue
		}
		if s := f.Tag.Get("status"); s != "" {
			e.Status, _ = strconv.Atoi(s)
		}
		if s := f.Tag.Get("code"); s != "" {
			e.Code = s
		}
		if s := f.Tag.Get("message"); s != "" {
			e.Message = s
		}
	}
	return e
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

// publicOf is what a channel sees.
func publicOf(f Failure) *Error {
	if e, ok := f.(*Error); ok {
		return e
	}
	e := *f.failure()
	e.Message = f.Error()
	e.Data = f
	if v := reflect.ValueOf(f); v.Kind() == reflect.Pointer {
		e.Data = v.Elem().Interface()
	}
	return &e
}

var codeRule = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)

// declare checks an error in a signature or in Wrap.
func (n *node) declare(f Failure) *Error {
	at := n.core.caller()
	t := reflect.TypeOf(f)
	if t == nil || t.Kind() != reflect.Struct {
		n.fail("%s: the error %v must be a struct, not a pointer or an interface", at, t)
		return &Error{}
	}
	e := publicOf(f)
	for x := range t.Fields() {
		s, ok := x.Tag.Lookup("status")
		shortcut, _, _ := strings.Cut(x.Type.Name(), "[")
		if ok && x.Anonymous && x.Type.PkgPath() == pkgPath && shortcut != "Fail" {
			n.fail("%s: %v already has the status of %s: remove status:%q, or use gowuwu.Fail", at, t, shortcut, s)
		}
	}
	switch {
	case e.kind != t:
		n.fail("%s: %v embeds an error made for %v: write [%s]", at, t, e.kind, t.Name())
	case e.Status < 400 || e.Status > 599:
		n.fail("%s: %v needs an error status, such as `status:\"402\"`", at, t)
	case !codeRule.MatchString(e.Code):
		n.fail("%s: %v has the code %q: use only a-z, 0-9 and _", at, t, e.Code)
	}
	if _, err := errorBody(t); err != nil {
		n.fail("%s: %w", at, err)
	}
	return e
}

func (c *Command) addError(e *Error) {
	i := slices.IndexFunc(c.Errors, func(old *Error) bool { return old.Code == e.Code })
	if i < 0 {
		c.Errors = append(c.Errors, e)
	} else if old := c.Errors[i]; old.kind != e.kind {
		c.node.core.errs = append(c.node.core.errs, fmt.Errorf("%v: %v and %v have the same code %q", c, old.kind, e.kind, e.Code))
	}
}

// Body is what goes in the reply with an error: the fields without the tag of a channel.
func (e *Error) Body() any {
	if e.Data == nil {
		return nil
	}
	body, err := errorBody(reflect.TypeOf(e.Data))
	if err != nil || len(body) == 0 {
		return nil
	}
	fields := make([]reflect.StructField, len(body))
	for i, m := range body {
		fields[i] = m.StructField
		fields[i].Anonymous, fields[i].Offset, fields[i].Index = false, 0, nil
	}
	v := reflect.New(reflect.StructOf(fields)).Elem()
	for i, m := range body {
		v.Field(i).Set(reflect.ValueOf(e.Data).FieldByIndex(m.index))
	}
	return v.Interface()
}

func errorBody(t reflect.Type) (body []member, err error) {
	if custom(t) {
		return nil, fmt.Errorf("%v has its own JSON, so its fields can't be in the reply: don't embed a type such as time.Time", t)
	}
	seen := map[string]bool{}
	for _, m := range members(t) {
		if err := channel.Check(m.Tag, channel.Error); err != nil {
			return nil, fmt.Errorf("%v.%s: %w", t, m.Name, err)
		}
		if isCookie(m.Type) && !channel.Tagged(m.Tag) {
			return nil, fmt.Errorf("%v.%s is a cookie: add http:\"header=Set-Cookie\"", t, m.Name)
		}
		if channel.Tagged(m.Tag) {
			continue
		}
		if seen[m.name] {
			return nil, fmt.Errorf("%v has two fields called %s", t, m.name)
		}
		seen[m.name] = true
		body = append(body, m)
	}
	return body, nil
}

type readError struct{ error }

func (e *readError) Unwrap() error { return e.error }
