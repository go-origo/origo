package httpclient

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"reflect"
	"strconv"
	"strings"
	"time"

	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/channel"
)

// Response is a response with its whole body.
type Response struct {
	// Status is the status code, such as 200.
	Status int
	Header http.Header
	Body   []byte
	// URL is the URL that answered, after redirects.
	URL *url.URL

	ctx       context.Context // of the request, for the log
	method    string
	redactURL bool
}

// Successful reports whether the status is 2xx.
func (r *Response) Successful() bool { return r.Status >= 200 && r.Status < 300 }

// Redirect reports whether the status is 3xx, such as when [Client.CheckRedirect] does not
// follow a redirect.
func (r *Response) Redirect() bool { return r.Status >= 300 && r.Status < 400 }

// Failed reports whether the status is 4xx or 5xx.
func (r *Response) Failed() bool { return r.ClientError() || r.ServerError() }

// ClientError reports whether the status is 4xx.
func (r *Response) ClientError() bool { return r.Status >= 400 && r.Status < 500 }

// ServerError reports whether the status is 5xx.
func (r *Response) ServerError() bool { return r.Status >= 500 && r.Status < 600 }

// Text returns the body as a string.
func (r *Response) Text() string { return string(r.Body) }

// JSON decodes the body as T, whatever the status. Fields that T does not have are ignored. A
// body that does not fit T is a [*DecodeError].
func (r *Response) JSON[T any]() (T, error) {
	var value T
	if err := channel.UnmarshalJSON(r.Body, &value); err != nil {
		var zero T
		return zero, &DecodeError{Response: r, Type: reflect.TypeFor[T]().String(), Err: err}
	}
	return value, nil
}

// EnsureSuccessful returns a [*StatusError] when the status is not 2xx.
func (r *Response) EnsureSuccessful() error {
	if r.Successful() {
		return nil
	}
	err := &StatusError{Response: r}
	if r.ctx != nil {
		warnUnavailable(r.ctx, err)
	}
	return err
}

// RetryAfter returns how long the Retry-After header of a 429 or 503 response asks to wait, and
// whether there is one. A date is compared with the clock of the app that ctx belongs to.
func (r *Response) RetryAfter(ctx context.Context) (time.Duration, bool) {
	if r.Status != http.StatusTooManyRequests && r.Status != http.StatusServiceUnavailable {
		return 0, false
	}
	value := strings.TrimSpace(r.Header.Get("Retry-After"))
	if seconds, err := strconv.ParseUint(value, 10, 64); err == nil {
		return time.Duration(min(seconds, math.MaxInt64/uint64(time.Second))) * time.Second, true
	}
	date, err := http.ParseTime(value)
	if err != nil {
		return 0, false
	}
	return max(date.Sub(core.Now(ctx)), 0), true
}

func (r *Response) display() string { return displayURL(r.URL, r.redactURL) }

// publicUnavailable is what the clients of the app see for an API that cannot answer now.
var publicUnavailable = core.ChannelError(channel.Key{}, core.CategoryUnavailable, "upstream_unavailable",
	"A service that this request needs is not available. Try again later.")

// ConnectionError is a request without a response: the host cannot be reached, TLS failed, or
// it timed out. A command that returns it is unavailable, 503 on HTTP.
type ConnectionError struct {
	Method string
	// URL is the URL without credentials, query string and fragment, and without its path
	// with [Client.RedactURL].
	URL string
	// Err is the cause. Its text may quote what the server sent, which Error leaves out.
	Err error

	timeout bool
}

// Error describes the failure without the query string or credentials of the URL.
func (e *ConnectionError) Error() string {
	why := "it timed out"
	if !e.timeout {
		why = reason(e.Err)
	}
	return fmt.Sprintf("httpclient: %s %s failed: %s", e.Method, e.URL, why)
}

// Unwrap returns the cause, and the public error for the channels.
func (e *ConnectionError) Unwrap() []error { return []error{e.Err, publicUnavailable} }

// Timeout reports whether a timeout of the client passed.
func (e *ConnectionError) Timeout() bool { return e.timeout }

// StatusError is a response whose status is not 2xx, where the request asked for one. A command
// that returns it is unavailable, 503 on HTTP, for a 429 or 503, and an internal error for any
// other status.
type StatusError struct {
	Response *Response
}

// Error describes the response without its body.
func (e *StatusError) Error() string {
	return strings.TrimRight(fmt.Sprintf("httpclient: %s %s returned %d %s",
		e.Response.method, e.Response.display(), e.Response.Status, http.StatusText(e.Response.Status)), " ")
}

// Unwrap returns the public error of a 429 or 503 for the channels, and nil for any other status.
func (e *StatusError) Unwrap() error {
	if e.Response.Status == http.StatusTooManyRequests || e.Response.Status == http.StatusServiceUnavailable {
		return publicUnavailable
	}
	return nil
}

// Permanent reports whether the same request would fail again: a 4xx status other than 408,
// 409 and 429. origo/queue does not try the job again.
func (e *StatusError) Permanent() bool {
	switch e.Response.Status {
	case http.StatusRequestTimeout, http.StatusConflict, http.StatusTooManyRequests:
		return false
	}
	return e.Response.ClientError()
}

// DecodeError is a body that [Response.JSON] cannot decode.
type DecodeError struct {
	Response *Response
	// Type is the Go type to decode.
	Type string
	// Err is the JSON error. Its text may quote the body, which Error leaves out.
	Err error
}

// Error describes the failure without quoting the body.
func (e *DecodeError) Error() string {
	why := "a value does not fit"
	semantic, isSemantic := errors.AsType[*json.SemanticError](e.Err)
	syntactic, isSyntactic := errors.AsType[*jsontext.SyntacticError](e.Err)
	switch {
	case len(e.Response.Body) == 0:
		why = "it is empty"
	case isSyntactic:
		why = fmt.Sprintf("not valid JSON at byte %d", syntactic.ByteOffset)
	case isSemantic && semantic.GoType != nil:
		why = fmt.Sprintf("the value at byte %d does not fit the Go type %v", semantic.ByteOffset, semantic.GoType)
	}
	return fmt.Sprintf("httpclient: the body of %s %s (%d) can't be decoded as %s: %s",
		e.Response.method, e.Response.display(), e.Response.Status, e.Type, why)
}

// Unwrap returns the JSON error.
func (e *DecodeError) Unwrap() error { return e.Err }
