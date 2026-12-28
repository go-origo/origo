// Package httpclient calls other APIs from origo apps, with timeouts, retries and typed
// JSON, on net/http.
//
// Importing the package registers it as an origo module: New and Run configure it from the
// HTTPCLIENT_* environment variables. Commands send requests with their invocation ctx:
//
//	res, err := httpclient.Get(ctx, "https://api.github.com/users/octocat")
//
//	repo, err := httpclient.Token(token).GetJSON[Repo](ctx, "https://api.github.com/repos/acme/shop")
//
//	res, err := httpclient.JSON(order).
//		Header("Idempotency-Key", order.ID).
//		EnsureSuccessful().
//		Post(ctx, "https://erp.example.com/orders")
//
// A client for an API, with its base URL and token, is configured once in bootstrap and used
// by its name:
//
//	Configure: func(cfg *origo.Config, env *origo.Env) {
//		origo.Section[httpclient.Config](cfg).Clients = map[string]*httpclient.Client{
//			"github": httpclient.BaseURL("https://api.github.com").
//				Token(env.Require("GITHUB_TOKEN")).Retry(3, 200*time.Millisecond),
//		}
//	},
//
//	repo, err := httpclient.Use("github").
//		URLParameters(map[string]string{"owner": in.Owner, "name": in.Name}).
//		GetJSON[Repo](ctx, "/repos/{owner}/{name}")
//
// The defaults, for each attempt of a request, are 30 seconds for the whole response, 10
// seconds to connect and 10 redirects:
//
//	HTTPCLIENT_TIMEOUT=30s
//	HTTPCLIENT_CONNECT_TIMEOUT=10s
//	HTTPCLIENT_USER_AGENT=acme/1.0
//
// # Errors
//
// A response is not an error, whatever its status, unless [Client.EnsureSuccessful],
// [Client.Retry] or a JSON method such as [Client.GetJSON] asks for a 2xx status. A
// [*ConnectionError], and a [*StatusError] of a 429 or 503, that a command returns reach its
// own client as unavailable, 503 on HTTP. Every other error is internal, so a 404 of the
// other API never becomes a 404 of the app: turn it into a declared failure where it means one.
//
//	if status, ok := errors.AsType[*httpclient.StatusError](err); ok && status.Response.Status == 404 {
//		return Repo{}, RepoNotFound{}
//	}
//
// The log has a warning with the cause of each request that ends as unavailable, and a debug
// line for each attempt. They and the error messages hold the method, scheme, host, path and
// status, never the query string, credentials or a body. Use [Client.RedactURL] for a URL whose
// path holds a secret.
//
// # Redirects
//
// A redirect to another origin, which is another scheme, host or port, keeps only the headers
// that describe the content, such as Accept and Content-Type, and User-Agent. Authorization,
// Cookie, X-Api-Key and any other header of the app stay behind. A 307 or 308 still sends the
// body of the request to the new host. If that holds a secret, return [http.ErrUseLastResponse]
// from a [Client.CheckRedirect] policy, which follows no redirect.
//
// # URLs from users
//
// The client requests any URL it is given, and follows its redirects, on internal networks
// too: such as http://localhost:6379 or the metadata address of a cloud provider. An app that
// takes a URL from a user must refuse such addresses itself, when it dials and not only when
// it reads the URL, with a [Client.Transport] of its own. To put a user's value in the path of
// a URL, use [Client.URLParameters].
//
// Tests answer requests without a network with origo/httpclient/httpclienttest.
package httpclient

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/go-origo/origo"
)

// Defaults of the module.
const (
	DefaultTimeout        = 30 * time.Second
	DefaultConnectTimeout = 10 * time.Second
	DefaultUserAgent      = "origo"
)

var (
	// ErrUnknownClient is returned when Use names a client that is not in Config.Clients.
	ErrUnknownClient = errors.New("httpclient: unknown client")
	// ErrNotFaked is returned in a test for a request that its fake cannot answer: no pattern
	// matches it, or its sequence has no answers left. Such a request is not retried.
	ErrNotFaked = errors.New("httpclient: no fake answers the request")
	// ErrBodyTooLarge is returned for a response whose body is larger than MaxBodyBytes.
	ErrBodyTooLarge = errors.New("httpclient: the response body is too large")
)

// Config is the configuration of the module. Override it in bootstrap with
// origo.Section[httpclient.Config](cfg).
type Config struct {
	// Timeout is how long an attempt of a request may take, with its whole response
	// (HTTPCLIENT_TIMEOUT). 0 is no limit. Client.Timeout replaces it.
	Timeout time.Duration
	// ConnectTimeout is how long connecting may take (HTTPCLIENT_CONNECT_TIMEOUT). 0 is no
	// limit. Client.ConnectTimeout replaces it.
	ConnectTimeout time.Duration
	// UserAgent is the User-Agent header of requests that set none
	// (HTTPCLIENT_USER_AGENT). Empty is DefaultUserAgent.
	UserAgent string
	// Clients are the clients that Use selects by name. Build each one with the functions
	// of this package, such as BaseURL.
	Clients map[string]*Client
	// Fake answers the requests of every client in a test. httpclienttest.Isolate sets it.
	Fake Fake
}

// Fake answers requests in tests, in place of the network. Use httpclienttest.Isolate.
type Fake interface {
	// Transport returns a transport that answers requests, or hands them to next, the
	// transport of the client.
	Transport(next http.RoundTripper) http.RoundTripper
}

var module = origo.Register(origo.Module[Config, *state]{
	Name: "httpclient",
	Default: Config{
		Timeout:        DefaultTimeout,
		ConnectTimeout: DefaultConnectTimeout,
		UserAgent:      DefaultUserAgent,
	},
	Env: func(c *Config, env *origo.Env) {
		c.Timeout = env.Duration("TIMEOUT", c.Timeout)
		c.ConnectTimeout = env.Duration("CONNECT_TIMEOUT", c.ConnectTimeout)
		c.UserAgent = env.String("USER_AGENT", c.UserAgent)
	},
	Validate: validate,
	Start:    start,
	Stop: func(_ context.Context, st *state) error {
		st.pool.CloseIdleConnections()
		return nil
	},
	Describe: describe,
})

type state struct {
	Config
	pool *http.Transport
}

func validate(cfg Config) error {
	var errs []error
	if cfg.Timeout < 0 {
		errs = append(errs, errors.New("HTTPCLIENT_TIMEOUT must not be negative"))
	}
	if cfg.ConnectTimeout < 0 {
		errs = append(errs, errors.New("HTTPCLIENT_CONNECT_TIMEOUT must not be negative"))
	}
	if !validHeaderValue(cfg.UserAgent) {
		errs = append(errs, errors.New("HTTPCLIENT_USER_AGENT contains control characters"))
	}
	for _, name := range slices.Sorted(maps.Keys(cfg.Clients)) {
		if err := validateClient(cfg.Clients[name]); err != nil {
			errs = append(errs, fmt.Errorf("client %q: %w", name, err))
		}
	}
	return errors.Join(errs...)
}

func validateClient(c *Client) error {
	switch {
	case c == nil:
		return errors.New("it is nil")
	case c.used:
		return errors.New("build it from another function than Use, such as BaseURL")
	}
	s := &settings{header: http.Header{}}
	c.apply(s)
	// A placeholder may stand for any part of the base URL.
	if s.err == nil && s.baseURL != "" && !strings.Contains(s.baseURL, "{") {
		if u, err := url.Parse(s.baseURL); err != nil || u.Scheme != "http" && u.Scheme != "https" || u.Host == "" {
			return errors.New("its BaseURL must start with http:// or https:// and a host")
		}
	}
	return s.err
}

func start(cfg Config) (*state, error) {
	cfg.UserAgent = cmp.Or(cfg.UserAgent, DefaultUserAgent)
	cfg.Clients = maps.Clone(cfg.Clients)
	return &state{Config: cfg, pool: newPool()}, nil
}

func describe(st *state) string {
	text := "timeout " + st.Timeout.String()
	if len(st.Clients) > 0 {
		text += ", clients: " + strings.Join(slices.Sorted(maps.Keys(st.Clients)), ", ")
	}
	return text
}

// connectTimeoutKey carries the connect timeout of a request to the pool that every client
// without a transport of its own shares.
type connectTimeoutKey struct{}

func newPool() *http.Transport {
	pool := &http.Transport{Proxy: http.ProxyFromEnvironment, ForceAttemptHTTP2: true}
	if t, ok := http.DefaultTransport.(*http.Transport); ok {
		pool = t.Clone()
	}
	pool.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		timeout, _ := ctx.Value(connectTimeoutKey{}).(time.Duration)
		dialer := net.Dialer{Timeout: timeout, KeepAlive: 30 * time.Second}
		return dialer.DialContext(ctx, network, address)
	}
	// The default of 2 opens a new connection for most of the requests that an app sends to one
	// API at the same time.
	pool.MaxIdleConnsPerHost = maxIdleConnsPerHost
	return pool
}

const maxIdleConnsPerHost = 64

// Use returns the client that Config.Clients holds under name. Options called on it apply to
// that request only. An unknown name fails the request with ErrUnknownClient.
func Use(name string) *Client { return &Client{name: name, used: true} }

// Get sends a GET request, as [Client.Get] does.
func Get(ctx context.Context, rawURL string) (*Response, error) { return (&Client{}).Get(ctx, rawURL) }

// Head sends a HEAD request, as [Client.Head] does.
func Head(ctx context.Context, rawURL string) (*Response, error) {
	return (&Client{}).Head(ctx, rawURL)
}

// Post sends a POST request without a body, as [Client.Post] does. For a body, start with
// [JSON], [Form], [Body] or [Attach].
func Post(ctx context.Context, rawURL string) (*Response, error) {
	return (&Client{}).Post(ctx, rawURL)
}

// Put sends a PUT request, as [Client.Put] does.
func Put(ctx context.Context, rawURL string) (*Response, error) { return (&Client{}).Put(ctx, rawURL) }

// Patch sends a PATCH request, as [Client.Patch] does.
func Patch(ctx context.Context, rawURL string) (*Response, error) {
	return (&Client{}).Patch(ctx, rawURL)
}

// Delete sends a DELETE request, as [Client.Delete] does.
func Delete(ctx context.Context, rawURL string) (*Response, error) {
	return (&Client{}).Delete(ctx, rawURL)
}

// GetJSON sends a GET request and decodes its response, as [Client.GetJSON] does.
func GetJSON[T any](ctx context.Context, rawURL string) (T, error) {
	return (&Client{}).GetJSON[T](ctx, rawURL)
}

// PostJSON sends a POST request and decodes its response, as [Client.PostJSON] does.
func PostJSON[T any](ctx context.Context, rawURL string) (T, error) {
	return (&Client{}).PostJSON[T](ctx, rawURL)
}

// PutJSON sends a PUT request and decodes its response, as [Client.PutJSON] does.
func PutJSON[T any](ctx context.Context, rawURL string) (T, error) {
	return (&Client{}).PutJSON[T](ctx, rawURL)
}

// PatchJSON sends a PATCH request and decodes its response, as [Client.PatchJSON] does.
func PatchJSON[T any](ctx context.Context, rawURL string) (T, error) {
	return (&Client{}).PatchJSON[T](ctx, rawURL)
}

// DeleteJSON sends a DELETE request and decodes its response, as [Client.DeleteJSON] does.
func DeleteJSON[T any](ctx context.Context, rawURL string) (T, error) {
	return (&Client{}).DeleteJSON[T](ctx, rawURL)
}

// Send sends a request with any method, as [Client.Send] does.
func Send(ctx context.Context, method, rawURL string) (*Response, error) {
	return (&Client{}).Send(ctx, method, rawURL)
}

// Stream sends a request and returns its response before the body, as [Client.Stream] does.
func Stream(ctx context.Context, method, rawURL string) (*http.Response, error) {
	return (&Client{}).Stream(ctx, method, rawURL)
}

// BaseURL returns a client with [Client.BaseURL].
func BaseURL(base string) *Client { return (&Client{}).BaseURL(base) }

// Header returns a client with [Client.Header].
func Header(name, value string) *Client { return (&Client{}).Header(name, value) }

// Headers returns a client with [Client.Headers].
func Headers(headers map[string]string) *Client { return (&Client{}).Headers(headers) }

// Accept returns a client with [Client.Accept].
func Accept(contentType string) *Client { return (&Client{}).Accept(contentType) }

// AcceptJSON returns a client with [Client.AcceptJSON].
func AcceptJSON() *Client { return (&Client{}).AcceptJSON() }

// Token returns a client with [Client.Token].
func Token(token string) *Client { return (&Client{}).Token(token) }

// BasicAuth returns a client with [Client.BasicAuth].
func BasicAuth(username, password string) *Client { return (&Client{}).BasicAuth(username, password) }

// UserAgent returns a client with [Client.UserAgent].
func UserAgent(userAgent string) *Client { return (&Client{}).UserAgent(userAgent) }

// Query returns a client with [Client.Query].
func Query(values url.Values) *Client { return (&Client{}).Query(values) }

// QueryParam returns a client with [Client.QueryParam].
func QueryParam(key, value string) *Client { return (&Client{}).QueryParam(key, value) }

// URLParameters returns a client with [Client.URLParameters].
func URLParameters(params map[string]string) *Client { return (&Client{}).URLParameters(params) }

// JSON returns a client with [Client.JSON].
func JSON(body any) *Client { return (&Client{}).JSON(body) }

// Form returns a client with [Client.Form].
func Form(values url.Values) *Client { return (&Client{}).Form(values) }

// Body returns a client with [Client.Body].
func Body(body []byte, contentType string) *Client { return (&Client{}).Body(body, contentType) }

// Attach returns a client with [Client.Attach].
func Attach(field string, file Attachment) *Client { return (&Client{}).Attach(field, file) }

// Timeout returns a client with [Client.Timeout].
func Timeout(timeout time.Duration) *Client { return (&Client{}).Timeout(timeout) }

// TotalTimeout returns a client with [Client.TotalTimeout].
func TotalTimeout(timeout time.Duration) *Client { return (&Client{}).TotalTimeout(timeout) }

// ConnectTimeout returns a client with [Client.ConnectTimeout].
func ConnectTimeout(timeout time.Duration) *Client { return (&Client{}).ConnectTimeout(timeout) }

// Transport returns a client with [Client.Transport].
func Transport(transport http.RoundTripper) *Client { return (&Client{}).Transport(transport) }

// CheckRedirect returns a client with [Client.CheckRedirect].
func CheckRedirect(policy func(req *http.Request, via []*http.Request) error) *Client {
	return (&Client{}).CheckRedirect(policy)
}

// Retry returns a client with [Client.Retry].
func Retry(times int, waits ...time.Duration) *Client { return (&Client{}).Retry(times, waits...) }

// RetryWhen returns a client with [Client.RetryWhen].
func RetryWhen(retry func(err error, attempt int) bool) *Client { return (&Client{}).RetryWhen(retry) }

// EnsureSuccessful returns a client with [Client.EnsureSuccessful].
func EnsureSuccessful() *Client { return (&Client{}).EnsureSuccessful() }

// RedactURL returns a client with [Client.RedactURL].
func RedactURL() *Client { return (&Client{}).RedactURL() }

// BeforeSending returns a client with [Client.BeforeSending].
func BeforeSending(hook func(req *http.Request) error) *Client {
	return (&Client{}).BeforeSending(hook)
}

// AfterResponse returns a client with [Client.AfterResponse].
func AfterResponse(hook func(res *Response)) *Client { return (&Client{}).AfterResponse(hook) }
