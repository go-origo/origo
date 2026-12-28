package httpclient

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
)

// MaxBodyBytes is the largest response body, decompressed, that a request reads into memory.
// Use [Client.Stream] for larger ones.
const MaxBodyBytes = 32 << 20

// maxErrorBodyBytes is how much of the body the error of a failed Stream holds.
const maxErrorBodyBytes = 8 << 10

// errTimedOut is the cause of the ctx of an attempt that takes longer than its timeout.
var errTimedOut = errors.New("timed out")

// outcome is the response of a request, of which one is set.
type outcome struct {
	whole  *Response
	stream *http.Response
}

func (c *Client) send(ctx context.Context, method, rawURL string, streaming bool) (outcome, error) {
	st, err := module.From(ctx)
	if err != nil {
		return outcome{}, err
	}
	s, err := c.settings(st)
	if err != nil {
		return outcome{}, err
	}
	u, err := s.resolve(rawURL)
	if err != nil {
		return outcome{}, err
	}
	body, err := s.body()
	if err != nil {
		return outcome{}, err
	}
	client := &http.Client{Transport: s.transport, CheckRedirect: s.redirect}
	if st.Fake != nil {
		client.Transport = st.Fake.Transport(s.transport)
	}
	var deadline time.Time
	if s.totalTimeout > 0 {
		deadline = time.Now().Add(s.totalTimeout)
	}
	for attempt := 1; ; attempt++ {
		result, err := s.attempt(ctx, client, method, u, body, streaming, deadline)
		wait, again := s.retry(ctx, err, attempt, deadline)
		if !again {
			warnUnavailable(ctx, err)
			return result, err
		}
		if st.Fake != nil {
			if !deadline.IsZero() {
				deadline = deadline.Add(-wait)
			}
			continue
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			err := &ConnectionError{Method: method, URL: s.display(u), Err: ended(ctx)}
			warnUnavailable(ctx, err)
			return outcome{}, err
		case <-timer.C:
		}
	}
}

// maxRedirects is the limit of net/http, which a policy replaces.
const maxRedirects = 10

// crossOrigin are the headers that a redirect to another origin keeps: the others may hold a
// secret, whether an option or a BeforeSending hook set them.
var crossOrigin = []string{"Accept", "Accept-Encoding", "Accept-Language", "Content-Encoding", "Content-Language", "Content-Type", "Range", "User-Agent"}

// redirect is the CheckRedirect of every request.
func (s *settings) redirect(req *http.Request, via []*http.Request) error {
	if first := via[0].URL; req.URL.Scheme != first.Scheme || req.URL.Host != first.Host {
		// net/http also adds a Referer with the query string of the last URL.
		maps.DeleteFunc(req.Header, func(name string, _ []string) bool { return !slices.Contains(crossOrigin, name) })
	}
	if s.checkRedirect != nil {
		return s.checkRedirect(req, via)
	}
	if len(via) >= maxRedirects {
		return fmt.Errorf("stopped after %d redirects", maxRedirects)
	}
	return nil
}

// retry reports whether to make another attempt after err, and how long to wait before it.
func (s *settings) retry(ctx context.Context, err error, attempt int, deadline time.Time) (time.Duration, bool) {
	if err == nil || attempt >= s.attempts || ctx.Err() != nil {
		return 0, false
	}
	status, failed := errors.AsType[*StatusError](err)
	if _, unreachable := errors.AsType[*ConnectionError](err); !failed && !unreachable {
		return 0, false
	}
	if s.retryWhen != nil && !s.retryWhen(err, attempt) {
		return 0, false
	}
	var backoff, asked time.Duration
	if n := len(s.waits); n > 0 {
		backoff = s.waits[min(attempt, n)-1]
	}
	if failed {
		asked, _ = status.Response.RetryAfter(ctx)
	}
	wait := max(backoff, asked)
	if !deadline.IsZero() {
		return wait, wait < time.Until(deadline)
	}
	return wait, asked <= backoff || s.timeout > 0 && asked <= s.timeout
}

// attemptTimeout returns how long an attempt that starts now may take, 0 for no limit.
func (s *settings) attemptTimeout(deadline time.Time) time.Duration {
	if deadline.IsZero() {
		return s.timeout
	}
	left := max(time.Until(deadline), time.Nanosecond)
	if s.timeout == 0 {
		return left
	}
	return min(left, s.timeout)
}

func (s *settings) attempt(ctx context.Context, client *http.Client, method string, u *url.URL, body *outgoing, streaming bool, deadline time.Time) (outcome, error) {
	attemptCtx, cancel := context.WithCancelCause(context.WithValue(ctx, connectTimeoutKey{}, s.connectTimeout))
	watch := newWatchdog(s.attemptTimeout(deadline), cancel)
	done := func() {
		watch.stop()
		cancel(nil)
	}
	req, err := s.request(attemptCtx, method, u, body)
	if err != nil {
		done()
		return outcome{}, err
	}
	started := time.Now()
	fail := func(err error) (outcome, error) {
		done()
		err = s.connectionError(ctx, attemptCtx, req, err)
		s.log(ctx, req.Method, req.URL, started, "error", err)
		return outcome{}, err
	}
	hres, err := client.Do(req)
	if err != nil {
		return fail(err)
	}
	// After redirects, the response names the request that got it. A custom transport may not set it.
	if hres.Request != nil {
		req = hres.Request
	}
	res := &Response{Status: hres.StatusCode, Header: hres.Header, URL: req.URL, ctx: ctx, method: req.Method, redactURL: s.redactURL}
	failed := s.ensureSuccessful && !res.Successful()
	tooLarge := false
	switch {
	case !streaming:
		res.Body, err = io.ReadAll(io.LimitReader(hres.Body, MaxBodyBytes+1))
		_ = hres.Body.Close()
		if err != nil {
			return fail(err)
		}
		done()
		if tooLarge = len(res.Body) > MaxBodyBytes; tooLarge {
			res.Body = res.Body[:MaxBodyBytes]
		}
	case failed:
		// The status matters more than an error of reading the body that describes it.
		res.Body, _ = io.ReadAll(io.LimitReader(hres.Body, maxErrorBodyBytes))
		_ = hres.Body.Close()
		done()
	default:
		watch.reset()
		hres.Body = &streamBody{ReadCloser: hres.Body, ctx: attemptCtx, method: res.method, url: res.display(), done: done, watch: watch}
	}
	s.log(ctx, res.method, res.URL, started, "status", res.Status)
	for _, hook := range s.afterResponse {
		hook(res)
	}
	switch {
	case failed:
		return outcome{}, &StatusError{Response: res}
	case tooLarge:
		return outcome{}, fmt.Errorf("%w: %s %s sent more than %d MiB: read it with Stream", ErrBodyTooLarge, res.method, res.display(), MaxBodyBytes>>20)
	case streaming:
		return outcome{stream: hres}, nil
	}
	return outcome{whole: res}, nil
}

// request returns the request of one attempt, after the BeforeSending hooks.
func (s *settings) request(ctx context.Context, method string, u *url.URL, body *outgoing) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, method, u.String(), http.NoBody)
	if err != nil {
		return nil, fmt.Errorf("httpclient: the request to %s is not valid: %s", s.display(u), reason(err))
	}
	req.Header = s.header.Clone()
	if host := req.Header.Get("Host"); host != "" {
		req.Host = host // net/http ignores the header
		req.Header.Del("Host")
	}
	req.GetBody = func() (io.ReadCloser, error) { return http.NoBody, nil }
	if body != nil {
		contents, err := body.open()
		if err != nil {
			return nil, err
		}
		req.Body, req.GetBody, req.ContentLength = contents, body.open, body.length
		if body.length == 0 {
			_ = contents.Close()
			req.Body = http.NoBody
		}
		// The type of a multipart form holds its boundary, so nothing may replace it.
		if req.Header.Get("Content-Type") == "" || strings.HasPrefix(body.contentType, "multipart/") {
			req.Header.Set("Content-Type", body.contentType)
		}
	}
	for _, hook := range s.beforeSending {
		if err := hook(req); err != nil {
			if req.Body != nil {
				_ = req.Body.Close()
			}
			return nil, err
		}
	}
	return req, nil
}

// connectionError returns the error of an attempt without a response.
func (s *settings) connectionError(ctx, attemptCtx context.Context, req *http.Request, err error) error {
	err = withoutURL(err)
	if errors.Is(err, ErrNotFaked) {
		return err
	}
	failed := &ConnectionError{Method: req.Method, URL: s.display(req.URL), Err: err}
	netErr, isNet := errors.AsType[net.Error](err)
	switch {
	case ctx.Err() != nil:
		failed.Err = ended(ctx)
	case context.Cause(attemptCtx) == errTimedOut: //nolint:errorlint // identity: the sentinel is the cause itself
		failed.Err, failed.timeout = context.DeadlineExceeded, true
	case isNet && netErr.Timeout():
		failed.timeout = true
	}
	return failed
}

func (s *settings) log(ctx context.Context, method string, u *url.URL, started time.Time, key string, value any) {
	slog.DebugContext(ctx, "http client request", "method", method, "url", s.display(u), key, value,
		"duration_ms", float64(time.Since(started).Microseconds())/1000)
}

// warnUnavailable logs err when the channels show it to a client as unavailable: core logs only
// internal errors, so nothing else tells an outage from a wrong host or certificate. A caller
// that has left is not a failure of the other API.
func warnUnavailable(ctx context.Context, err error) {
	if errors.Is(err, publicUnavailable) && !errors.Is(ctx.Err(), context.Canceled) {
		slog.WarnContext(ctx, "http client request failed", "error", err)
	}
}

// ended returns why ctx ended, an error that matches both ctx.Err() and context.Cause(ctx).
func ended(ctx context.Context) error {
	err, cause := ctx.Err(), context.Cause(ctx)
	if errors.Is(cause, err) {
		return cause
	}
	return &endedError{err: err, cause: cause}
}

type endedError struct{ err, cause error }

func (e *endedError) Error() string   { return e.cause.Error() }
func (e *endedError) Unwrap() []error { return []error{e.err, e.cause} }

// watchdog cancels an attempt when its timeout passes without a reset.
type watchdog struct {
	timeout time.Duration
	timer   *time.Timer // nil without a timeout
}

func newWatchdog(timeout time.Duration, cancel context.CancelCauseFunc) *watchdog {
	w := &watchdog{timeout: timeout}
	if timeout > 0 {
		w.timer = time.AfterFunc(timeout, func() { cancel(errTimedOut) })
	}
	return w
}

func (w *watchdog) reset() {
	if w.timer != nil {
		w.timer.Reset(w.timeout)
	}
}

func (w *watchdog) stop() {
	if w.timer != nil {
		w.timer.Stop()
	}
}

// streamBody is the body of Stream, whose timeout limits each wait for more of it.
type streamBody struct {
	io.ReadCloser
	ctx         context.Context
	method, url string
	done        func()
	watch       *watchdog
}

func (b *streamBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	switch {
	case err == nil:
		b.watch.reset()
	case err != io.EOF && context.Cause(b.ctx) == errTimedOut: //nolint:errorlint // identity: the sentinel is the cause itself
		err = &ConnectionError{Method: b.method, URL: b.url, Err: context.DeadlineExceeded, timeout: true}
		warnUnavailable(context.WithoutCancel(b.ctx), err)
	}
	return n, err
}

func (b *streamBody) Close() error {
	b.done()
	return b.ReadCloser.Close()
}
