// Package httpclienttest answers the requests that an app sends with origo/httpclient, without
// a network, and records them.
//
//	opts, web := httpclienttest.Isolate(bootstrap.Options())
//	web.Respond("GET api.github.com/repos/*", httpclienttest.JSON(200, Repo{Stars: 9}))
//
//	c := origotest.New(t, opts)
//	c.HTTP("GET /repos/acme/shop").OK()
//
//	httpclienttest.AssertSentCount(t, web, 1)
//
// Hooks and retries work as with a real API, but there are no waits between retries. A request
// that no pattern matches fails with [httpclient.ErrNotFaked].
package httpclienttest

import (
	"bytes"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/httpclient"
	"github.com/go-origo/origo/internal/channel"
)

// Fake answers and records the requests of one app. It is safe for concurrent use.
type Fake struct {
	mu      sync.Mutex
	answers []patternAnswer
	stray   []pattern
	sent    []*Request
}

type patternAnswer struct {
	pattern pattern
	answer  Answer
}

// Isolate returns o with a new Fake that answers the requests of every client, those of
// httpclient.Config.Clients too. Each app gets its own, so tests can run in parallel.
func Isolate[S any](o origo.Options[S]) (origo.Options[S], *Fake) {
	f := &Fake{}
	configure := o.Configure
	o.Configure = func(cfg *origo.Config, env *origo.Env) {
		if configure != nil {
			configure(cfg, env)
		}
		origo.Section[httpclient.Config](cfg).Fake = f
	}
	return o, f
}

// Respond answers the requests that match pattern with answer, and returns f. The first pattern
// that matches a request wins:
//
//	web.Respond("GET api.github.com/repos/*", httpclienttest.JSON(200, repo)).
//		Respond("POST api.stripe.com/*", httpclienttest.JSON(402, declined)).
//		Respond("example.com/health", httpclienttest.Status(503))
//
// A pattern is an optional method and the end of a URL with its query string, where * is any
// text: "github.com/*" matches https://api.github.com/user, and "example.com/users" does not
// match https://example.com/users?page=2. It is compared with the URL as sent and with its
// percent-encoding decoded.
func (f *Fake) Respond(pattern string, answer Answer) *Fake {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.answers = append(f.answers, patternAnswer{parsePattern(pattern), answer})
	return f
}

// AllowStrayRequests lets the requests that match one of patterns, and none of
// [Fake.Respond], reach the network, such as a server of the test, and returns f.
func (f *Fake) AllowStrayRequests(patterns ...string) *Fake {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, p := range patterns {
		f.stray = append(f.stray, parsePattern(p))
	}
	return f
}

// Sent returns the requests that were answered or let through, in order, each retry too.
func (f *Fake) Sent() []*Request {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.sent)
}

// Transport implements [httpclient.Fake].
func (f *Fake) Transport(next http.RoundTripper) http.RoundTripper { return transport{f, next} }

type transport struct {
	fake *Fake
	next http.RoundTripper
}

func (t transport) RoundTrip(req *http.Request) (*http.Response, error) {
	sent, err := snapshot(req)
	if err == nil {
		err = req.Context().Err()
	}
	if err != nil {
		closeBody(req)
		return nil, err
	}
	answer, stray := t.fake.match(sent)
	if stray {
		return t.next.RoundTrip(req)
	}
	closeBody(req)
	if answer == nil {
		target := req.URL.Scheme + "://" + req.URL.Host + req.URL.EscapedPath()
		if req.URL.RawQuery != "" {
			target += " with a query string"
		}
		return nil, fmt.Errorf("%w: no pattern matches %s %s: add it with Respond, or let it reach the network with AllowStrayRequests", httpclient.ErrNotFaked, sent.Method, target)
	}
	response, err := answer.answer(sent)
	if err != nil {
		return nil, err
	}
	return &http.Response{
		Status:        fmt.Sprintf("%d %s", response.status, http.StatusText(response.status)),
		StatusCode:    response.status,
		Proto:         "HTTP/1.1",
		ProtoMajor:    1,
		ProtoMinor:    1,
		Header:        response.header.Clone(),
		Body:          io.NopCloser(bytes.NewReader(response.body)),
		ContentLength: int64(len(response.body)),
		Request:       req,
	}, nil
}

// match returns the answer to req, or whether it goes to the network, and records it when it is
// either.
func (f *Fake) match(req *Request) (answer Answer, stray bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, a := range f.answers {
		if a.pattern.matches(req) {
			f.sent = append(f.sent, req)
			return a.answer, false
		}
	}
	if slices.ContainsFunc(f.stray, func(p pattern) bool { return p.matches(req) }) {
		f.sent = append(f.sent, req)
		return nil, true
	}
	return nil, false
}

func closeBody(req *http.Request) {
	if req.Body != nil {
		_ = req.Body.Close()
	}
}

// pattern is a parsed pattern of Respond.
type pattern struct {
	method string // "" is any
	parts  []string
}

func parsePattern(text string) pattern {
	var p pattern
	if method, rest, ok := strings.Cut(text, " "); ok && method != "" && strings.Trim(method, "ABCDEFGHIJKLMNOPQRSTUVWXYZ") == "" {
		p.method, text = method, strings.TrimLeft(rest, " ")
	}
	p.parts = strings.Split(text, "*")
	return p
}

func (p pattern) matches(req *Request) bool {
	if p.method != "" && p.method != req.Method {
		return false
	}
	if p.matchesURL(req.URL) {
		return true
	}
	decoded, err := url.PathUnescape(req.URL)
	return err == nil && p.matchesURL(decoded)
}

// matchesURL also ignores a slash at the end of u.
func (p pattern) matchesURL(u string) bool {
	trimmed, slash := strings.CutSuffix(u, "/")
	return p.matchesText(u) || slash && p.matchesText(trimmed)
}

// matchesText reports whether text ends with the parts, in order and with anything between
// them. The earliest place for each part but the last leaves the most text for the rest.
func (p pattern) matchesText(text string) bool {
	last := len(p.parts) - 1
	for _, part := range p.parts[:last] {
		i := strings.Index(text, part)
		if i < 0 {
			return false
		}
		text = text[i+len(part):]
	}
	return strings.HasSuffix(text, p.parts[last])
}

// AssertSent fails the test unless match returns true for a request that was sent.
func AssertSent(t testing.TB, f *Fake, match func(req *Request) bool) {
	t.Helper()
	if sent := f.Sent(); !slices.ContainsFunc(sent, match) {
		t.Fatalf("no matching request was sent. Sent:\n%s", describe(sent))
	}
}

// AssertNotSent fails the test if match returns true for a request that was sent.
func AssertNotSent(t testing.TB, f *Fake, match func(req *Request) bool) {
	t.Helper()
	sent := f.Sent()
	if i := slices.IndexFunc(sent, match); i >= 0 {
		t.Fatalf("%s %s was sent. Sent:\n%s", sent[i].Method, sent[i].URL, describe(sent))
	}
}

// AssertSentCount fails the test unless want requests were sent, each retry counted.
func AssertSentCount(t testing.TB, f *Fake, want int) {
	t.Helper()
	if sent := f.Sent(); len(sent) != want {
		t.Fatalf("%d requests were sent, want %d. Sent:\n%s", len(sent), want, describe(sent))
	}
}

// AssertNothingSent fails the test if a request was sent.
func AssertNothingSent(t testing.TB, f *Fake) {
	t.Helper()
	AssertSentCount(t, f, 0)
}

func describe(sent []*Request) string {
	if len(sent) == 0 {
		return "  (nothing)"
	}
	var lines strings.Builder
	for _, req := range sent {
		fmt.Fprintf(&lines, "  %s %s\n", req.Method, req.URL)
	}
	return lines.String()
}

// Request is a request as the app sent it.
type Request struct {
	Method string
	// URL is the whole URL, with its query string.
	URL string
	// Header holds every header, the User-Agent too.
	Header http.Header
	// Body is the body, empty for a multipart form: see Data and Files.
	Body []byte
	// Files are the files of a multipart form.
	Files []File

	fields url.Values
}

// File is a file of a multipart form.
type File struct {
	Field       string
	Name        string
	ContentType string
	Contents    []byte
}

// HasHeader reports whether the header name was sent with value.
func (r *Request) HasHeader(name, value string) bool {
	return slices.Contains(r.Header.Values(name), value)
}

// HasFile reports whether a file called name was sent under field.
func (r *Request) HasFile(field, name string) bool {
	return slices.ContainsFunc(r.Files, func(f File) bool { return f.Field == field && f.Name == name })
}

// JSON decodes the body as T.
func (r *Request) JSON[T any]() (T, error) {
	var value T
	err := channel.UnmarshalJSON(r.Body, &value)
	return value, err
}

// Data returns the members of a JSON object, or the first value of each field of a form. It is
// nil for any other body.
func (r *Request) Data() map[string]any {
	fields := r.fields
	if mediaType, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); mediaType == "application/x-www-form-urlencoded" {
		fields, _ = url.ParseQuery(string(r.Body))
	}
	if fields == nil {
		var data map[string]any
		if json.Unmarshal(r.Body, &data) != nil {
			return nil
		}
		return data
	}
	data := make(map[string]any, len(fields))
	for name := range fields {
		data[name] = fields.Get(name)
	}
	return data
}

// snapshot records req and leaves its body to be sent.
func snapshot(req *http.Request) (*Request, error) {
	sent := &Request{Method: req.Method, URL: req.URL.String(), Header: req.Header.Clone()}
	if req.Body == nil || req.Body == http.NoBody {
		return sent, nil
	}
	body := req.Body
	if req.GetBody != nil {
		var err error
		if body, err = req.GetBody(); err != nil {
			return nil, err
		}
		defer func() { _ = body.Close() }()
	} else {
		// A BeforeSending hook replaced the body with one that reads only once.
		contents, err := io.ReadAll(body)
		if err != nil {
			return nil, err
		}
		_ = body.Close()
		body, req.Body = io.NopCloser(bytes.NewReader(contents)), io.NopCloser(bytes.NewReader(contents))
	}
	mediaType, params, _ := mime.ParseMediaType(req.Header.Get("Content-Type"))
	if mediaType != "multipart/form-data" {
		var err error
		sent.Body, err = io.ReadAll(body)
		return sent, err
	}
	sent.fields = url.Values{}
	form := multipart.NewReader(body, params["boundary"])
	for {
		part, err := form.NextPart()
		if errors.Is(err, io.EOF) {
			return sent, nil
		}
		if err != nil {
			return nil, err
		}
		contents, err := io.ReadAll(part)
		if err != nil {
			return nil, err
		}
		if part.FileName() == "" {
			sent.fields.Add(part.FormName(), string(contents))
			continue
		}
		sent.Files = append(sent.Files, File{Field: part.FormName(), Name: part.FileName(), ContentType: part.Header.Get("Content-Type"), Contents: contents})
	}
}
