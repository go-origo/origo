package plan

import (
	"context"
	"encoding/base64"
	"math"
	"reflect"
	"strconv"
	"strings"
	"time"

	"github.com/go-origo/origo/internal/channel"
)

// UpsertOpt is a conflict target or update set of an upsert.
type UpsertOpt struct {
	update bool
	cols   []string
}

// NewUpsert returns an upsert option.
func NewUpsert(update bool, cols []string) UpsertOpt {
	return UpsertOpt{update, append([]string(nil), cols...)}
}

// Parts returns whether the option is the update set, and its columns.
func (o UpsertOpt) Parts() (bool, []string) { return o.update, o.cols }

// PageCap returns the largest page size of the app of ctx. Package db sets it.
var PageCap func(ctx context.Context) (int, error)

// PageReq is a request for page Number of Size rows.
type PageReq struct{ number, size int }

// NewPage returns a page request, checked when used.
func NewPage(number, size int) PageReq { return PageReq{number, size} }

// Number returns the requested page number, from 1.
func (p PageReq) Number() int { return p.number }

// Size returns the requested page size.
func (p PageReq) Size() int { return p.size }

func checkSize(ctx context.Context, size int) error {
	limit, err := PageCap(ctx)
	if err != nil {
		return err
	}
	if size < 1 || size > limit {
		return Fail(ErrInvalidQuery, "paginate", "", "the page size must be between 1 and "+strconv.Itoa(limit))
	}
	return nil
}

// Window checks the request and returns the offset of its first row.
func (p PageReq) Window(ctx context.Context) (int, error) {
	if err := checkSize(ctx, p.size); err != nil {
		return 0, err
	}
	if p.number < 1 {
		return 0, Fail(ErrInvalidQuery, "paginate", "", "page numbers start at 1")
	}
	if p.number-1 > (math.MaxInt32-1)/p.size {
		return 0, Fail(ErrInvalidQuery, "paginate", "", "the page number is out of range")
	}
	return (p.number - 1) * p.size, nil
}

// CursorReq is a request for Size rows after a cursor token.
type CursorReq struct {
	token string
	size  int
}

// NewCursor returns a cursor request, checked when used.
func NewCursor(token string, size int) CursorReq { return CursorReq{token, size} }

// Token returns the cursor token; empty starts at the first row.
func (c CursorReq) Token() string { return c.token }

// Size returns the requested page size.
func (c CursorReq) Size() int { return c.size }

// Check checks the requested size.
func (c CursorReq) Check(ctx context.Context) error { return checkSize(ctx, c.size) }

// maxToken bounds a cursor token, which is untrusted input.
const maxToken = 2048

// cursorV is the token format version.
const cursorV = 1

type token struct {
	V int      `json:"v"`
	O string   `json:"o"`
	K []string `json:"k"`
}

// orderKey identifies an order: "col:a,col:d".
func orderKey(cols []string, desc []bool) string {
	var b strings.Builder
	for i, c := range cols {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(c)
		if desc[i] {
			b.WriteString(":d")
		} else {
			b.WriteString(":a")
		}
	}
	return b.String()
}

func badCursor(detail string) error { return Fail(ErrInvalidQuery, "cursor", "", detail) }

// EncodeCursor encodes the order values of the last row of a page.
func EncodeCursor(cols []string, desc []bool, vals []reflect.Value) (string, error) {
	t := token{V: cursorV, O: orderKey(cols, desc), K: make([]string, len(vals))}
	for i, v := range vals {
		s, err := encodeKey(v)
		if err != nil {
			return "", err
		}
		t.K[i] = s
	}
	data, err := channel.MarshalJSON(t)
	if err != nil {
		return "", badCursor("cannot encode the cursor")
	}
	return base64.RawURLEncoding.EncodeToString(data), nil
}

// cursorType reports whether encodeKey and decodeKey handle t.
func cursorType(t reflect.Type) bool {
	if t == timeT {
		return true
	}
	switch t.Kind() {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64,
		reflect.String, reflect.Bool:
		return true
	}
	return false
}

func encodeKey(v reflect.Value) (string, error) {
	if v.Type() == timeT {
		return v.Interface().(time.Time).UTC().Format(time.RFC3339Nano), nil
	}
	switch v.Kind() {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return strconv.FormatInt(v.Int(), 10), nil
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return strconv.FormatUint(v.Uint(), 10), nil
	case reflect.String:
		return v.String(), nil
	case reflect.Bool:
		return strconv.FormatBool(v.Bool()), nil
	}
	return "", Fail(ErrUnsupported, "cursor", "", "cursor columns must be integers, strings, booleans or time.Time")
}

// DecodeCursor checks token against the order and returns its values typed
// like the order fields.
func DecodeCursor(tok string, cols []string, desc []bool, types []reflect.Type) ([]any, error) {
	if len(tok) > maxToken {
		return nil, badCursor("the cursor is too long")
	}
	data, err := base64.RawURLEncoding.DecodeString(tok)
	if err != nil {
		return nil, badCursor("malformed cursor")
	}
	var t token
	if err := channel.UnmarshalJSON(data, &t); err != nil {
		return nil, badCursor("malformed cursor")
	}
	if t.V != cursorV {
		return nil, badCursor("unknown cursor version")
	}
	if t.O != orderKey(cols, desc) || len(t.K) != len(types) {
		return nil, badCursor("the cursor belongs to another order")
	}
	out := make([]any, len(types))
	for i, typ := range types {
		v, err := decodeKey(t.K[i], typ)
		if err != nil {
			return nil, err
		}
		out[i] = v
	}
	return out, nil
}

func decodeKey(s string, t reflect.Type) (any, error) {
	v := reflect.New(t).Elem()
	if t == timeT {
		tm, err := time.Parse(time.RFC3339Nano, s)
		if err != nil {
			return nil, badCursor("malformed cursor value")
		}
		return tm, nil
	}
	switch t.Kind() {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		n, err := strconv.ParseInt(s, 10, t.Bits())
		if err != nil {
			return nil, badCursor("malformed cursor value")
		}
		v.SetInt(n)
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		n, err := strconv.ParseUint(s, 10, t.Bits())
		if err != nil {
			return nil, badCursor("malformed cursor value")
		}
		v.SetUint(n)
	case reflect.String:
		v.SetString(s)
	case reflect.Bool:
		b, err := strconv.ParseBool(s)
		if err != nil {
			return nil, badCursor("malformed cursor value")
		}
		v.SetBool(b)
	default:
		return nil, Fail(ErrUnsupported, "cursor", "", "cursor columns must be integers, strings, booleans or time.Time")
	}
	return v.Interface(), nil
}

// Seek returns the condition for rows after vals in the order cols/desc:
// c1 > v1 OR (c1 = v1 AND c2 > v2) ..., with < for descending columns.
func Seek(cols []string, desc []bool, vals []any) Predicate {
	ors := make([]Predicate, len(cols))
	for i := range cols {
		op := OpGT
		if desc[i] {
			op = OpLT
		}
		parts := make([]Predicate, 0, i+1)
		for j := range i {
			parts = append(parts, Compare(OpEq, cols[j], vals[j]))
		}
		parts = append(parts, Compare(op, cols[i], vals[i]))
		ors[i] = Group(OpAnd, parts)
	}
	return Group(OpOr, ors)
}

// OrderFields resolves order columns to the fields of d holding their
// values in a result row; qualified names use their last segment.
func OrderFields(d *Desc, cols []string) ([][]int, []reflect.Type, error) {
	paths := make([][]int, len(cols))
	types := make([]reflect.Type, len(cols))
	for i, c := range cols {
		name := c
		if _, after, ok := strings.Cut(c, "."); ok {
			name = after
		}
		// A scalar destination has no fields, and no model to look in.
		if d.Scalar {
			return nil, nil, Fail(ErrInvalidQuery, "cursor", c, "the order column must be a field of the result")
		}
		j, ok := d.Lookup(name)
		if !ok {
			return nil, nil, Fail(ErrInvalidQuery, "cursor", c, "the order column must be a field of the result")
		}
		col := d.Columns[j]
		ft := d.Type.FieldByIndex(col.Path).Type
		if col.Nullable || col.JSON || ft.Kind() == reflect.Pointer {
			return nil, nil, Fail(ErrInvalidQuery, "cursor", c, "cursor order columns must not be nullable")
		}
		// Checked up front, not only once a page has more rows to encode.
		if !cursorType(ft) {
			return nil, nil, Fail(ErrUnsupported, "cursor", c, "cursor columns must be integers, strings, booleans or time.Time")
		}
		paths[i], types[i] = col.Path, ft
	}
	return paths, types, nil
}
