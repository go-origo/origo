package httpclient

import (
	"cmp"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/go-origo/origo/internal/channel"
)

// Client is a set of options for requests, built with the functions of this package or
// returned by [Use]. Each method that sets an option returns a new client and leaves its
// receiver as it was, so a client is safe to share between goroutines. A request uses the
// configuration, and in a test the fake, of the app that its ctx belongs to; with another ctx,
// such as context.Background, it fails.
type Client struct {
	name    string
	used    bool // made by Use, whose name may be empty
	options []func(*settings)
}

// settings are the options of one request.
type settings struct {
	transport      http.RoundTripper
	pool           http.RoundTripper
	checkRedirect  func(req *http.Request, via []*http.Request) error
	timeout        time.Duration
	totalTimeout   time.Duration
	connectTimeout time.Duration
	beforeSending  []func(req *http.Request) error
	afterResponse  []func(res *Response)

	baseURL     string
	header      http.Header
	query       url.Values
	params      map[string]string
	payload     payload
	attachments []attachment

	attempts         int
	waits            []time.Duration
	retryWhen        func(err error, attempt int) bool
	ensureSuccessful bool
	redactURL        bool

	// err is the first invalid option, which the request fails with.
	err error
}

func (s *settings) invalid(err error) { s.err = cmp.Or(s.err, err) }

func (c *Client) apply(s *settings) {
	for _, option := range c.options {
		option(s)
	}
}

func (c *Client) with(option func(*settings)) *Client {
	next := *c
	next.options = append(slices.Clip(c.options), option)
	return &next
}

// settings returns the options of a request of c: the app's configuration, then those of the
// client that Use named, then c's own.
func (c *Client) settings(st *state) (*settings, error) {
	s := &settings{
		transport:      st.pool,
		pool:           st.pool,
		timeout:        st.Timeout,
		connectTimeout: st.ConnectTimeout,
		header:         http.Header{"User-Agent": {st.UserAgent}},
	}
	if c.used {
		named, ok := st.Clients[c.name]
		if !ok {
			return nil, fmt.Errorf("%w %q: add it to httpclient.Config.Clients in Configure", ErrUnknownClient, c.name)
		}
		named.apply(s)
	}
	c.apply(s)
	return s, s.err
}

// BaseURL returns a client that resolves relative URLs against base: with
// "https://api.example.com/v1", both "/users" and "users" request
// "https://api.example.com/v1/users". The query parameters of base come before those of the
// URL.
//
// A URL that starts with http:// or https:// is used as it is, with the headers of the client,
// its token among them. So never request a URL or path that a user chose, which could send the
// token to another host: put the user's value in a placeholder with [Client.URLParameters].
func (c *Client) BaseURL(base string) *Client {
	return c.with(func(s *settings) { s.baseURL = base })
}

// Header returns a client that sets the header name to value, in place of an earlier value. An
// invalid name or value fails the request, or the app's startup for one of Config.Clients.
// Host replaces the host of the URL in the request, but not the server it goes to.
func (c *Client) Header(name, value string) *Client {
	return c.with(func(s *settings) {
		switch {
		case !validHeaderName(name):
			s.invalid(fmt.Errorf("httpclient: %q is not a valid header name", name))
		case !validHeaderValue(value):
			s.invalid(fmt.Errorf("httpclient: the value of the %s header contains control characters", name))
		default:
			s.header.Set(name, value)
		}
	})
}

// Headers returns a client that sets each of headers, as [Client.Header] does.
func (c *Client) Headers(headers map[string]string) *Client {
	for _, name := range slices.Sorted(maps.Keys(headers)) {
		c = c.Header(name, headers[name])
	}
	return c
}

// Accept returns a client that sets the Accept header.
func (c *Client) Accept(contentType string) *Client { return c.Header("Accept", contentType) }

// AcceptJSON returns a client that sets the Accept header to application/json.
func (c *Client) AcceptJSON() *Client { return c.Accept("application/json") }

// Token returns a client that sends token as a bearer token in the Authorization header. An
// empty token, such as that of a variable that is not set, fails like an invalid header.
func (c *Client) Token(token string) *Client {
	if token == "" {
		return c.with(func(s *settings) { s.invalid(errors.New("httpclient: Token got an empty token")) })
	}
	return c.Header("Authorization", "Bearer "+token)
}

// BasicAuth returns a client that sends username and password in the Authorization header.
func (c *Client) BasicAuth(username, password string) *Client {
	return c.Header("Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(username+":"+password)))
}

// UserAgent returns a client that sets the User-Agent header.
func (c *Client) UserAgent(userAgent string) *Client { return c.Header("User-Agent", userAgent) }

// Query returns a client that adds values to the query string, after the parameters of the URL
// and of earlier calls.
func (c *Client) Query(values url.Values) *Client {
	values = cloneValues(values)
	return c.with(func(s *settings) {
		if s.query == nil {
			s.query = url.Values{}
		}
		for key, list := range values {
			s.query[key] = append(s.query[key], list...)
		}
	})
}

// QueryParam returns a client that adds one parameter to the query string.
func (c *Client) QueryParam(key, value string) *Client { return c.Query(url.Values{key: {value}}) }

// URLParameters returns a client that fills the {name} placeholders of the URL:
//
//	httpclient.URLParameters(map[string]string{"owner": owner, "name": name}).
//		Get(ctx, "https://api.github.com/repos/{owner}/{name}")
//
// A value fills one path segment, percent-encoded, and cannot be empty, "." or "..", so it
// never changes the path around it. {+name} inserts a value as it is, such as a whole base
// URL. A placeholder without a value fails the request.
func (c *Client) URLParameters(params map[string]string) *Client {
	params = maps.Clone(params)
	return c.with(func(s *settings) {
		if s.params == nil {
			s.params = map[string]string{}
		}
		maps.Copy(s.params, params)
	})
}

// JSON returns a client that sends body as JSON. A body that does not encode fails the
// request. A time.Duration is a string such as "1m30s", as everywhere in origo.
func (c *Client) JSON(body any) *Client {
	encoded, err := channel.MarshalJSON(body)
	if err != nil {
		return c.with(func(s *settings) {
			s.invalid(fmt.Errorf("httpclient: the JSON body can't be encoded: %w", err))
		})
	}
	return c.Body(encoded, "application/json")
}

// Form returns a client that sends values as a form: URL-encoded, or multipart next to the
// files of [Client.Attach].
func (c *Client) Form(values url.Values) *Client {
	values = cloneValues(values)
	return c.with(func(s *settings) { s.payload = payload{form: values} })
}

// Body returns a client that sends body, which it does not copy, as contentType.
func (c *Client) Body(body []byte, contentType string) *Client {
	return c.with(func(s *settings) {
		s.payload = payload{bytes: body, contentType: contentType}
	})
}

// Attach returns a client that sends file under field in a multipart form, with the fields of
// [Client.Form]. Call it again for more files, under the same field or another.
func (c *Client) Attach(field string, file Attachment) *Client {
	return c.with(func(s *settings) {
		s.attachments = append(s.attachments, attachment{field: field, Attachment: file})
	})
}

// Timeout returns a client whose requests, or each attempt with [Client.Retry], may take this
// long with the whole response. 0 is no limit. With [Client.Stream] it limits the wait for the
// headers and then each wait for more of the body.
func (c *Client) Timeout(timeout time.Duration) *Client {
	return c.duration("Timeout", timeout, func(s *settings) { s.timeout = timeout })
}

// TotalTimeout returns a client that limits the attempts of [Client.Retry] and the waits
// between them together. An attempt gets the shorter of what is left and [Client.Timeout], and
// there is no retry when its wait would pass the limit. 0, the default, is no limit.
func (c *Client) TotalTimeout(timeout time.Duration) *Client {
	return c.duration("TotalTimeout", timeout, func(s *settings) { s.totalTimeout = timeout })
}

// ConnectTimeout returns a client whose requests wait this long to connect. 0 is no limit. It
// replaces an earlier [Client.Transport].
func (c *Client) ConnectTimeout(timeout time.Duration) *Client {
	return c.duration("ConnectTimeout", timeout, func(s *settings) {
		s.transport, s.connectTimeout = s.pool, timeout
	})
}

func (c *Client) duration(name string, d time.Duration, option func(*settings)) *Client {
	if d < 0 {
		option = func(s *settings) { s.invalid(fmt.Errorf("httpclient: %s must not be negative", name)) }
	}
	return c.with(option)
}

// Transport returns a client that sends requests with transport, such as an [*http.Transport]
// with a proxy or a client certificate. It has its own connections, so give one transport to a
// client of Config.Clients instead of making one for each request. The fake of a test answers
// its requests too.
func (c *Client) Transport(transport http.RoundTripper) *Client {
	return c.with(func(s *settings) {
		if transport == nil {
			s.invalid(errors.New("httpclient: Transport got nil"))
			return
		}
		s.transport = transport
	})
}

// CheckRedirect returns a client that asks policy before it follows a redirect, as the field of
// [http.Client] does, in place of the limit of 10 redirects. A policy that returns
// [http.ErrUseLastResponse] returns the redirect as the response. A request to another origin
// has already lost the headers that the package documentation names, and policy may set them
// again for a host it trusts.
func (c *Client) CheckRedirect(policy func(req *http.Request, via []*http.Request) error) *Client {
	return c.with(func(s *settings) { s.checkRedirect = policy })
}

// Retry returns a client that makes up to times attempts of a request that gets no response or
// a status other than 2xx, which is an error as with [Client.EnsureSuccessful]. It waits as
// long as waits says before each new attempt, and repeats the last one:
//
//	httpclient.Retry(3, 100*time.Millisecond)
//	httpclient.Retry(5, 100*time.Millisecond, 200*time.Millisecond, 400*time.Millisecond)
//
// The Retry-After header of a 429 or 503 makes the wait longer, up to [Client.Timeout] or what
// [Client.TotalTimeout] leaves; when the server asks for more, the request fails at once. A
// request ends when its ctx does.
//
// Requests are never retried without Retry. It applies to every method, so give a POST that
// must not happen twice an idempotency key that the API knows. Each attempt sends the body from
// its start.
//
// With the fake of a test there are no waits, but they still count for TotalTimeout.
func (c *Client) Retry(times int, waits ...time.Duration) *Client {
	waits = slices.Clone(waits)
	return c.with(func(s *settings) {
		s.attempts, s.waits, s.ensureSuccessful = times, waits, true
	})
}

// RetryWhen returns a client whose [Client.Retry] only retries when retry returns true for the
// error of the attempt, a [*ConnectionError] or a [*StatusError], and its number, from 1. To
// give up at once on a status that will not change, such as 401 or 404:
//
//	httpclient.Retry(3, 100*time.Millisecond).RetryWhen(func(err error, _ int) bool {
//		status, ok := errors.AsType[*httpclient.StatusError](err)
//		return !ok || !status.Permanent()
//	})
func (c *Client) RetryWhen(retry func(err error, attempt int) bool) *Client {
	return c.with(func(s *settings) { s.retryWhen = retry })
}

// EnsureSuccessful returns a client whose requests fail with a [*StatusError] when the status
// is not 2xx.
func (c *Client) EnsureSuccessful() *Client {
	return c.with(func(s *settings) { s.ensureSuccessful = true })
}

// RedactURL returns a client whose errors and log lines hold only the scheme and host of its
// URLs, for one whose path is a secret, such as the webhook URL of a chat service.
func (c *Client) RedactURL() *Client {
	return c.with(func(s *settings) { s.redactURL = true })
}

// BeforeSending returns a client that calls hook with each attempt before it is sent, such as to
// sign it. An error of hook fails the request, without a retry. To read the body, use
// req.GetBody, which is never nil. A hook that replaces the body also sets req.GetBody and
// req.ContentLength. Redirects do not run it again.
func (c *Client) BeforeSending(hook func(req *http.Request) error) *Client {
	return c.with(func(s *settings) { s.beforeSending = append(s.beforeSending, hook) })
}

// AfterResponse returns a client that calls hook with each response, that of an attempt that is
// retried too. With [Client.Stream], the Body of a response that is not an error is nil.
func (c *Client) AfterResponse(hook func(res *Response)) *Client {
	return c.with(func(s *settings) { s.afterResponse = append(s.afterResponse, hook) })
}

// Get sends a GET request, as [Client.Send] does.
func (c *Client) Get(ctx context.Context, rawURL string) (*Response, error) {
	return c.Send(ctx, http.MethodGet, rawURL)
}

// Head sends a HEAD request, as [Client.Send] does.
func (c *Client) Head(ctx context.Context, rawURL string) (*Response, error) {
	return c.Send(ctx, http.MethodHead, rawURL)
}

// Post sends a POST request, as [Client.Send] does, with the body of [Client.JSON],
// [Client.Form], [Client.Body] or [Client.Attach].
func (c *Client) Post(ctx context.Context, rawURL string) (*Response, error) {
	return c.Send(ctx, http.MethodPost, rawURL)
}

// Put sends a PUT request, as [Client.Send] does.
func (c *Client) Put(ctx context.Context, rawURL string) (*Response, error) {
	return c.Send(ctx, http.MethodPut, rawURL)
}

// Patch sends a PATCH request, as [Client.Send] does.
func (c *Client) Patch(ctx context.Context, rawURL string) (*Response, error) {
	return c.Send(ctx, http.MethodPatch, rawURL)
}

// Delete sends a DELETE request, as [Client.Send] does.
func (c *Client) Delete(ctx context.Context, rawURL string) (*Response, error) {
	return c.Send(ctx, http.MethodDelete, rawURL)
}

// GetJSON sends a GET request and decodes the JSON of its response as T, as [Response.JSON]
// does. A status other than 2xx is a [*StatusError].
func (c *Client) GetJSON[T any](ctx context.Context, rawURL string) (T, error) {
	return sendJSON[T](ctx, c, http.MethodGet, rawURL)
}

// PostJSON sends a POST request and decodes its response as [Client.GetJSON] does. The body to
// send is that of [Client.JSON] or another option.
func (c *Client) PostJSON[T any](ctx context.Context, rawURL string) (T, error) {
	return sendJSON[T](ctx, c, http.MethodPost, rawURL)
}

// PutJSON sends a PUT request and decodes its response as [Client.GetJSON] does.
func (c *Client) PutJSON[T any](ctx context.Context, rawURL string) (T, error) {
	return sendJSON[T](ctx, c, http.MethodPut, rawURL)
}

// PatchJSON sends a PATCH request and decodes its response as [Client.GetJSON] does.
func (c *Client) PatchJSON[T any](ctx context.Context, rawURL string) (T, error) {
	return sendJSON[T](ctx, c, http.MethodPatch, rawURL)
}

// DeleteJSON sends a DELETE request and decodes its response as [Client.GetJSON] does.
func (c *Client) DeleteJSON[T any](ctx context.Context, rawURL string) (T, error) {
	return sendJSON[T](ctx, c, http.MethodDelete, rawURL)
}

func sendJSON[T any](ctx context.Context, c *Client, method, rawURL string) (T, error) {
	res, err := c.EnsureSuccessful().Send(ctx, method, rawURL)
	if err != nil {
		var zero T
		return zero, err
	}
	return res.JSON[T]()
}

// Send sends a request with any method and reads the whole response, up to [MaxBodyBytes]. A
// response of any status is returned without an error, unless [Client.EnsureSuccessful] or
// [Client.Retry] asks for a 2xx status. A request without a response is a [*ConnectionError].
func (c *Client) Send(ctx context.Context, method, rawURL string) (*Response, error) {
	res, err := c.send(ctx, method, rawURL, false)
	return res.whole, err
}

// Stream sends a request and returns its response as soon as the headers arrive, for a body
// that is large or comes in pieces. Close its Body. The options, retries among them, work as
// with [Client.Send] until then. After that, [Client.Timeout] limits the time from the end of
// one read to the end of the next, the work of the app between them too, and a read that is
// later fails with a [*ConnectionError]. For slow work on each piece, set a longer Timeout or 0.
func (c *Client) Stream(ctx context.Context, method, rawURL string) (*http.Response, error) {
	res, err := c.send(ctx, method, rawURL, true)
	return res.stream, err
}

func cloneValues(values url.Values) url.Values {
	clone := make(url.Values, len(values))
	for key, list := range values {
		clone[key] = slices.Clone(list)
	}
	return clone
}

func validHeaderName(name string) bool {
	return name != "" && !strings.ContainsFunc(name, func(r rune) bool {
		return r > '~' || r <= ' ' || strings.ContainsRune(`"(),/:;<=>?@[\]{}`, r)
	})
}

func validHeaderValue(value string) bool {
	return !strings.ContainsFunc(value, func(r rune) bool { return r < ' ' && r != '\t' || r == 0x7f })
}
