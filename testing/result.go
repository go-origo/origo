package origotest

import (
	"bytes"
	"encoding/json/v2"
	"errors"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/channel"
)

// Result holds the normalized outcome of one HTTP, CLI, or MCP call.
type Result struct {
	Channel    string      // "http", "cli", "mcp"
	StatusCode int         // HTTP status, CLI exit code (core.ExitCode), or 0/1 for MCP isError
	Headers    http.Header // HTTP only
	Body       []byte      // JSON output: HTTP body, CLI stdout, or MCP structuredContent / text
	Stderr     []byte      // CLI only
	Err        *core.Error // public error decoded from problem+json, CLI output, or MCP error

	t       testing.TB
	client  *Client
	reports *reports
}

// OK asserts that the call succeeded with no error.
func (r *Result) OK() *Result {
	r.t.Helper()
	if r.Err != nil {
		r.t.Errorf("%s: expected success, got error (%s/%s): %s", r.Channel, r.Err.Category, r.Err.Code, r.Err.Error())
		return r
	}
	if r.Channel == "http" && (r.StatusCode < 200 || r.StatusCode >= 300) {
		r.t.Errorf("http: expected 2xx status, got %d (%s)", r.StatusCode, strings.TrimSpace(string(r.Body)))
	} else if r.Channel != "http" && r.StatusCode != 0 {
		r.t.Errorf("%s: expected status 0, got %d", r.Channel, r.StatusCode)
	}
	return r
}

// Status asserts the HTTP status code, CLI exit code, or MCP status (0/1).
func (r *Result) Status(want int) *Result {
	r.t.Helper()
	if r.StatusCode != want {
		r.t.Errorf("%s: status = %d, want %d (body: %s)", r.Channel, r.StatusCode, want, strings.TrimSpace(string(r.Body)))
	}
	return r
}

// JSON asserts that the value at a dotted path (such as "title" or "items.0.title")
// in Body equals want after a JSON round-trip.
func (r *Result) JSON(path string, want any) *Result {
	r.t.Helper()
	got, ok := r.jsonAt(path)
	if !ok {
		return r
	}
	wantNorm, err := normalizeJSONValue(want)
	if err != nil {
		r.t.Errorf("%s: JSON(%q): marshal want: %v", r.Channel, path, err)
		return r
	}
	if !reflect.DeepEqual(got, wantNorm) {
		r.t.Errorf("%s: JSON(%q) = %#v, want %#v (body: %s)", r.Channel, path, got, wantNorm, strings.TrimSpace(string(r.Body)))
	}
	return r
}

// JSONEq asserts that the entire Body matches want as JSON, ignoring key order
// and whitespace. want may be a JSON string, []byte, or any Go value.
func (r *Result) JSONEq(want any) *Result {
	r.t.Helper()
	var gotVal any
	if err := channel.UnmarshalJSON(r.Body, &gotVal); err != nil {
		r.t.Errorf("%s: JSONEq: decode body %q: %v", r.Channel, string(r.Body), err)
		return r
	}
	var wantVal any
	switch w := want.(type) {
	case string:
		if err := channel.UnmarshalJSON([]byte(w), &wantVal); err != nil {
			r.t.Errorf("%s: JSONEq: decode want string %q: %v", r.Channel, w, err)
			return r
		}
	case []byte:
		if err := channel.UnmarshalJSON(w, &wantVal); err != nil {
			r.t.Errorf("%s: JSONEq: decode want bytes %q: %v", r.Channel, string(w), err)
			return r
		}
	default:
		var err error
		wantVal, err = normalizeJSONValue(w)
		if err != nil {
			r.t.Errorf("%s: JSONEq: normalize want: %v", r.Channel, err)
			return r
		}
	}
	if !reflect.DeepEqual(gotVal, wantVal) {
		gotCanon, _ := channel.MarshalJSON(gotVal, json.Deterministic(true))
		wantCanon, _ := channel.MarshalJSON(wantVal, json.Deterministic(true))
		r.t.Errorf("%s: JSONEq:\n got: %s\nwant: %s", r.Channel, gotCanon, wantCanon)
	}
	return r
}

// Category asserts that the call failed with the given core.Category.
func (r *Result) Category(want core.Category) *Result {
	r.t.Helper()
	if r.Err == nil {
		r.t.Errorf("%s: expected error category %q, got success (status %d, body %q)", r.Channel, want, r.StatusCode, strings.TrimSpace(string(r.Body)))
		return r
	}
	if r.Err.Category != want {
		r.t.Errorf("%s: error category = %q, want %q (code=%q, message=%q)", r.Channel, r.Err.Category, want, r.Err.Code, r.Err.Message)
	}
	return r
}

// Code asserts that the call failed with the given error code.
func (r *Result) Code(want string) *Result {
	r.t.Helper()
	if r.Err == nil {
		r.t.Errorf("%s: expected error code %q, got success (status %d)", r.Channel, want, r.StatusCode)
		return r
	}
	if r.Err.Code != want {
		r.t.Errorf("%s: error code = %q, want %q (category=%q, message=%q)", r.Channel, r.Err.Code, want, r.Err.Category, r.Err.Message)
	}
	return r
}

// Field asserts that a validation error contains a FieldError for name, and
// (when msg is non-empty) that its message contains msg.
func (r *Result) Field(name, msg string) *Result {
	r.t.Helper()
	if r.Err == nil {
		r.t.Errorf("%s: expected field error on %q, got success", r.Channel, name)
		return r
	}
	for _, f := range r.Err.Fields {
		if f.Field == name {
			if msg == "" || strings.Contains(f.Message, msg) {
				return r
			}
			r.t.Errorf("%s: field %q message = %q, want substring %q", r.Channel, name, f.Message, msg)
			return r
		}
	}
	r.t.Errorf("%s: field %q not found in validation errors %+v", r.Channel, name, r.Err.Fields)
	return r
}

// Header asserts an HTTP response header value.
func (r *Result) Header(key, want string) *Result {
	r.t.Helper()
	if got := r.Headers.Get(key); got != want {
		r.t.Errorf("%s: header %q = %q, want %q", r.Channel, key, got, want)
	}
	return r
}

// Decode unmarshals Body into dst using origo's shared JSON codec.
func (r *Result) Decode(dst any) *Result {
	r.t.Helper()
	if err := channel.UnmarshalJSON(r.Body, dst); err != nil {
		r.t.Errorf("%s: Decode: %v (body: %q)", r.Channel, err, strings.TrimSpace(string(r.Body)))
	}
	return r
}

// ErrorIs asserts that r failed with the declared failure type T and returns the
// decoded value (including extra JSON fields from HTTP problem+json or CLI data).
func ErrorIs[T core.Failure](t testing.TB, r *Result) T {
	t.Helper()
	var zero T
	if r == nil || r.Err == nil {
		t.Errorf("ErrorIs[%T]: expected an error, got success", zero)
		return zero
	}
	if r.Err.Data != nil {
		if got, ok := r.Err.Data.(T); ok {
			return got
		}
		if got, ok := errors.AsType[T](r.Err.Data); ok {
			return got
		}
		t.Errorf("%s: ErrorIs[%T]: got %T (%s)", r.Channel, zero, r.Err.Data, r.Err.Error())
		return zero
	}

	targetType := reflect.TypeFor[T]()
	if r.client != nil {
		if meta, ok := r.client.errsByType[targetType]; ok {
			if r.Err.Category != meta.category || (r.Err.Code != "" && r.Err.Code != meta.code) {
				t.Errorf("%s: ErrorIs[%T]: got (%s/%s), want (%s/%s)",
					r.Channel, zero, r.Err.Category, r.Err.Code, meta.category, meta.code)
				return zero
			}
			var decoded T
			if r.Channel == "http" && len(bytes.TrimSpace(r.Body)) > 0 {
				if err := channel.UnmarshalJSON(r.Body, &decoded); err != nil {
					t.Errorf("%s: ErrorIs[%T]: decode body: %v", r.Channel, zero, err)
					return zero
				}
			}
			return decoded
		}
	}

	t.Errorf("%s: ErrorIs[%T]: failure type not declared on this app (got %s/%s: %s)",
		r.Channel, zero, r.Err.Category, r.Err.Code, r.Err.Message)
	return zero
}

func (r *Result) jsonAt(path string) (any, bool) {
	r.t.Helper()
	var cur any
	if err := channel.UnmarshalJSON(r.Body, &cur); err != nil {
		r.t.Errorf("%s: JSON(%q): decode body %q: %v", r.Channel, path, strings.TrimSpace(string(r.Body)), err)
		return nil, false
	}
	if path == "" {
		return cur, true
	}
	for seg := range strings.SplitSeq(path, ".") {
		switch node := cur.(type) {
		case map[string]any:
			next, ok := node[seg]
			if !ok {
				r.t.Errorf("%s: JSON(%q): key %q not found in %v", r.Channel, path, seg, node)
				return nil, false
			}
			cur = next
		case []any:
			idx, err := strconv.Atoi(seg)
			if err != nil || idx < 0 || idx >= len(node) {
				r.t.Errorf("%s: JSON(%q): index %q out of range for slice of length %d", r.Channel, path, seg, len(node))
				return nil, false
			}
			cur = node[idx]
		default:
			r.t.Errorf("%s: JSON(%q): cannot descend into %T at %q", r.Channel, path, cur, seg)
			return nil, false
		}
	}
	return cur, true
}

func normalizeJSONValue(v any) (any, error) {
	b, err := channel.MarshalJSON(v)
	if err != nil {
		return nil, err
	}
	var out any
	if err := channel.UnmarshalJSON(b, &out); err != nil {
		return nil, err
	}
	return out, nil
}
