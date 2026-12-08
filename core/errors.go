package core

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"runtime"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"unicode"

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

// Failure is an error that clients can see. It embeds one of the types below, and T is its
// own type: the code and the message come from its name.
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
type Result[L failures] interface{ error }

type failures interface{ list() []Failure }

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
	origin       *Info
	typ          *errorType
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

// Internal is the public representation of an unexpected failure.
var Internal = ChannelError(channel.Key{}, CategoryInternal, "internal", "internal error")

// ExitCode maps an error category to a process exit status.
func ExitCode(err error) int {
	if err == nil {
		return 0
	}
	var category Category
	if e, ok := errors.AsType[*Error](err); ok && e != nil {
		category = e.Category
	} else if f, ok := errors.AsType[Failure](err); ok && !isNil(f) {
		category, _ = f.failure()
	}
	switch category {
	case CategoryInvalid:
		return 2
	case CategoryUnauthenticated:
		return 3
	case CategoryForbidden:
		return 4
	case CategoryNotFound:
		return 5
	case CategoryConflict:
		return 6
	case CategoryLimited:
		return 7
	case CategoryUnavailable:
		return 8
	case CategoryTimeout:
		return 9
	default:
		return 1
	}
}

type errorType struct {
	code, message  string
	tag            reflect.StructTag
	categoryFields int
	body           []Field
	headers        []Field
	fastBody       bool
	err            error
}

var errorTypes cache[*errorType]

func errorInfo(t reflect.Type) *errorType { return errorTypes.get(t, readErrorType) }

var (
	pkgPath = reflect.TypeFor[Error]().PkgPath()
	modPath = strings.TrimSuffix(pkgPath, "/core")
)

type requestTimeout struct {
	Timeout[requestTimeout] `code:"timeout" message:"request timed out"`
}

func isErrorCode(s string) bool {
	if s == "" || s[0] < 'a' || s[0] > 'z' {
		return false
	}
	for i := 1; i < len(s); i++ {
		c := s[i]
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '_' {
			return false
		}
	}
	return true
}

func readErrorType(t reflect.Type) *errorType {
	name, _, _ := strings.Cut(t.Name(), "[")
	e := &errorType{message: strings.Join(words(name), " ")}
	e.code = strings.ReplaceAll(e.message, " ", "_")
	if t.Kind() != reflect.Struct {
		e.err = fmt.Errorf("the error %v must be a struct", t)
		return e
	}
	bodyNames := map[string]bool{}
	for f := range t.Fields() {
		if f.Anonymous && f.Type.Kind() == reflect.Pointer {
			e.err = errors.Join(e.err, fmt.Errorf("%v.%s: embedded pointer fields are not supported", t, f.Name))
			continue
		}
		if f.Anonymous && isCategoryType(f.Type) {
			e.categoryFields++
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
		x := Field{Name: jsonName, Type: f.Type, Tag: f.Tag, index: f.Index, singleIdx: singleIndex(f.Index)}
		_, _, isHTTP := channel.Tag(f.Tag, "http")
		switch {
		case isHTTP && jsonName == "":
			_, x.Name, _ = channel.Tag(f.Tag, "http")
			if !headerType(f.Type, x.Name) {
				e.err = errors.Join(e.err, fmt.Errorf("%v.%s (%v) cannot be written as HTTP header %q", t, f.Name, f.Type, x.Name))
			}
			e.headers = append(e.headers, x)
		case !isHTTP && jsonName != "":
			if jsonName != "-" {
				if bodyNames[jsonName] {
					e.err = errors.Join(e.err, fmt.Errorf("%v has duplicate error body field %q", t, jsonName))
				}
				bodyNames[jsonName] = true
				e.body = append(e.body, x)
			}
		default:
			e.err = errors.Join(e.err, fmt.Errorf("%v.%s needs either json or the tag of a channel", t, f.Name))
		}
	}
	if e.categoryFields != 1 {
		e.err = errors.Join(e.err, fmt.Errorf("%v must embed exactly one origo error category by value", t))
	}
	if !isErrorCode(e.code) {
		e.err = errors.Join(e.err, fmt.Errorf("%v has the code %q: use only a-z, 0-9 and _", t, e.code))
	} else if isReservedErrorCode(e.code) {
		e.err = errors.Join(e.err, fmt.Errorf("%v uses reserved built-in error code %q", t, e.code))
	}
	e.fastBody = true
	for _, f := range e.body {
		if !isFastErrorBodyType(f.Type) {
			e.fastBody = false
			break
		}
	}
	return e
}

func isFastErrorBodyType(t reflect.Type) bool {
	if t.PkgPath() != "" {
		return false
	}
	k := t.Kind()
	return k == reflect.String || (k >= reflect.Int && k <= reflect.Int64) ||
		(k >= reflect.Uint && k <= reflect.Uint64) || k == reflect.Bool
}

func isReservedErrorCode(code string) bool {
	switch code {
	case "invalid_input", "internal", "invalid_args", "unknown_command", "invalid_body", "body_too_large", "unsupported_body",
		"aborted", "bad_request", "unknown_method", "shutting_down", "busy":
		return true
	default:
		return false
	}
}

func isCategoryType(t reflect.Type) bool {
	if t.PkgPath() != pkgPath {
		return false
	}
	name, _, _ := strings.Cut(t.Name(), "[")
	switch name {
	case "Invalid", "Unauthenticated", "Forbidden", "NotFound", "Conflict", "Limited", "Unavailable", "Timeout":
		return true
	default:
		return false
	}
}

func wrapField(t reflect.Type, f reflect.StructField, err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("%v.%s: %w", t, f.Name, err)
}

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

func hasDefaultErrorMethod(t reflect.Type) bool {
	vm, vOk := t.MethodByName("Error")
	pm, pOk := reflect.PointerTo(t).MethodByName("Error")
	return vOk && pOk && isAutogeneratedMethod(vm) && isAutogeneratedMethod(pm)
}

func isAutogeneratedMethod(m reflect.Method) bool {
	fn := runtime.FuncForPC(m.Func.Pointer())
	if fn == nil {
		return false
	}
	file, _ := fn.FileLine(fn.Entry())
	return file == "<autogenerated>"
}

func declare(f Failure) (*Error, error) {
	t := reflect.TypeOf(f)
	if t == nil || t.Kind() != reflect.Struct {
		return nil, fmt.Errorf("the error %v must be a struct, not a pointer or an interface", t)
	}
	info := errorInfo(t)
	if info.err != nil {
		return nil, info.err
	}
	category, self := f.failure()
	if self != t {
		return nil, fmt.Errorf("%v embeds an error made for %v: write [%s]", t, self, t.Name())
	}
	return &Error{
		Category:     category,
		Code:         info.code,
		Message:      info.message,
		Tag:          info.tag,
		Data:         f,
		defaultError: hasDefaultErrorMethod(t),
		typ:          info,
	}, nil
}

// public is what a channel gets. An undeclared error is only in the log.
func (c *Info) public(ctx context.Context, ch string, v *View, err error, onRawError func(error)) (result error) {
	defer func() {
		if p := recover(); p != nil {
			if onRawError == nil {
				slog.ErrorContext(ctx, "panic translating command error", "command", c.String(), slog.Group("panic", "value", p, "stack", string(debug.Stack())))
			}
			result = Internal
		}
	}()
	if onRawError != nil {
		onRawError(err)
	}
	switch x := err.(type) {
	case *Error:
		if x != nil && x.builtin {
			return c.publicBuiltin(ctx, ch, x, err, onRawError)
		}
	case *readError:
		if x != nil {
			return x.error
		}
	case *invocationPanic:
		if x != nil {
			if onRawError == nil {
				slog.ErrorContext(ctx, "command panicked", "command", c.String(), "channel", ch,
					slog.Group("panic", "value", x.value, "stack", x.stack))
			}
			return Internal
		}
	case Failure:
		return c.publicFailure(ctx, ch, v, x, err, onRawError)
	default:
		if bad, ok := errors.AsType[*Error](err); ok && bad != nil && bad.builtin {
			return c.publicBuiltin(ctx, ch, bad, err, onRawError)
		}
		if read, ok := errors.AsType[*readError](err); ok && read != nil {
			return read.error
		}
		if p, ok := errors.AsType[*invocationPanic](err); ok && p != nil {
			if onRawError == nil {
				slog.ErrorContext(ctx, "command panicked", "command", c.String(), "channel", ch,
					slog.Group("panic", "value", p.value, "stack", p.stack))
			}
			return Internal
		}
		if f, ok := errors.AsType[Failure](err); ok {
			return c.publicFailure(ctx, ch, v, f, err, onRawError)
		}
	}
	if onRawError == nil {
		slog.ErrorContext(ctx, "command failed", "command", c.String(), "channel", ch, "error", err)
	}
	return Internal
}

func (c *Info) publicBuiltin(ctx context.Context, ch string, bad *Error, err error, onRawError func(error)) error {
	if bad.origin == nil || bad.origin == c {
		return bad
	}
	if onRawError == nil {
		slog.ErrorContext(ctx, "nested command failed", "command", c.String(), "channel", ch,
			"origin", bad.origin.String(), "error", err)
	}
	return Internal
}

func (c *Info) publicFailure(ctx context.Context, ch string, v *View, f Failure, origErr error, onRawError func(error)) error {
	t := reflect.TypeOf(f)
	if t.Kind() == reflect.Pointer {
		if reflect.ValueOf(f).IsNil() {
			if onRawError == nil {
				slog.ErrorContext(ctx, "command returned a nil failure", "command", c.String(), "channel", ch, "type", t)
			}
			return Internal
		}
		t = t.Elem()
	}
	var declared *Error
	if v.singleErr != nil && t == v.singleErrType {
		declared = v.singleErr
	} else {
		declared = v.errMap[t]
	}
	if declared != nil {
		e := *declared
		if !declared.defaultError {
			e.Message = f.Error()
		}
		e.Data = f
		return &e
	}
	if onRawError == nil {
		slog.ErrorContext(ctx, "command failed", "command", c.String(), "channel", ch,
			"error", fmt.Errorf("%v isn't declared by the command, middleware or resolvers: %w", t, origErr))
	}
	return Internal
}

type readError struct{ error }

// Body lists the fields that belong in the public payload.
func (e *Error) Body() []Field {
	if e.typ == nil {
		return nil
	}
	return slices.Clone(e.typ.body)
}

// Headers lists the fields that belong in response headers.
func (e *Error) Headers() []Field {
	if e.typ == nil {
		return nil
	}
	return slices.Clone(e.typ.headers)
}

// Value retrieves a payload or header field from the original failure.
func (e *Error) Value(f Field) reflect.Value {
	return fieldAt(reflect.Indirect(reflect.ValueOf(e.Data)), f.singleIdx, f.index)
}

// WriteBodyFast appends simple primitive body fields as JSON object members (each prefixed with ',')
// directly into buf. Returns false if any field requires full JSON marshaling.
func (e *Error) WriteBodyFast(_ channel.Key, buf *bytes.Buffer) bool {
	if e.typ == nil || len(e.typ.body) == 0 {
		return true
	}
	if !e.typ.fastBody || e.Data == nil {
		return false
	}
	v := reflect.Indirect(reflect.ValueOf(e.Data))
	var numBuf [24]byte
	for _, f := range e.typ.body {
		buf.WriteByte(',')
		channel.AppendJSONString(buf, f.Name)
		buf.WriteByte(':')
		fv := fieldAt(v, f.singleIdx, f.index)
		switch k := f.Type.Kind(); {
		case k == reflect.String:
			channel.AppendJSONString(buf, fv.String())
		case k >= reflect.Int && k <= reflect.Int64:
			buf.Write(strconv.AppendInt(numBuf[:0], fv.Int(), 10))
		case k >= reflect.Uint && k <= reflect.Uint64:
			buf.Write(strconv.AppendUint(numBuf[:0], fv.Uint(), 10))
		case k == reflect.Bool:
			if fv.Bool() {
				buf.WriteString("true")
			} else {
				buf.WriteString("false")
			}
		}
	}
	return true
}

// WriteBody writes the fields of Body inside an open JSON object.
func (e *Error) WriteBody(enc *jsontext.Encoder) error {
	if e.typ == nil || len(e.typ.body) == 0 {
		return nil
	}
	v := reflect.Indirect(reflect.ValueOf(e.Data))
	for _, f := range e.typ.body {
		if err := enc.WriteToken(jsontext.String(f.Name)); err != nil {
			return err
		}
		if err := writeErrorBodyValue(enc, f.Type, fieldAt(v, f.singleIdx, f.index)); err != nil {
			return err
		}
	}
	return nil
}

func writeErrorBodyValue(enc *jsontext.Encoder, t reflect.Type, fv reflect.Value) error {
	if t.PkgPath() == "" {
		switch k := t.Kind(); {
		case k == reflect.String:
			return enc.WriteToken(jsontext.String(fv.String()))
		case k >= reflect.Int && k <= reflect.Int64:
			return enc.WriteToken(jsontext.Int(fv.Int()))
		case k >= reflect.Uint && k <= reflect.Uint64:
			return enc.WriteToken(jsontext.Uint(fv.Uint()))
		case k == reflect.Bool:
			return enc.WriteToken(jsontext.Bool(fv.Bool()))
		}
	}
	return channel.MarshalJSONEncode(enc, fv.Interface())
}
