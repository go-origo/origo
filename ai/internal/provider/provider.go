// Package provider holds what the drivers of origo/ai share: AI_URL, one streamed POST on
// net/http, the ai errors it ends in, and the schemas of structured output.
package provider

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"iter"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/go-origo/origo/ai"
)

const (
	maxError      = 64 << 10
	maxDetail     = 500
	maxEvent      = 16 << 20
	maxRetryAfter = 24 * time.Hour
)

// API is an endpoint with its credentials.
type API struct {
	// Name is that of the provider, such as "Anthropic".
	Name string
	// Base is the address without a slash at the end.
	Base string
	// Key may be empty for a server of one's own.
	Key string
	// NoCredit are the error codes of an account that can't pay.
	NoCredit []string
}

// ParseURL reads an AI_URL: scheme://KEY@default for the service itself, whose address is
// base, or an http or https address with the key, if any, as its user.
func ParseURL(raw, scheme, base string) (address, key string, err error) {
	form := "must be an address such as http://localhost:11434/v1, or https://KEY@host/v1 with a key"
	if scheme != "" {
		form = "must be " + scheme + "://KEY@default, or an http or https address such as https://KEY@proxy.example.com"
	}
	bad := errors.New(form)
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.RawQuery != "" || u.Fragment != "" {
		return "", "", bad // err would quote the key
	}
	if u.User != nil {
		key = u.User.Username()
		if _, ok := u.User.Password(); ok {
			return "", "", bad
		}
	}
	if strings.ContainsFunc(key, func(r rune) bool { return r <= ' ' || r > '~' }) {
		return "", "", errors.New("the key must be printable ASCII")
	}
	switch {
	case scheme != "" && u.Scheme == scheme:
		if u.Host != "default" || key == "" || strings.Trim(u.Path, "/") != "" {
			return "", "", bad
		}
		return base, key, nil
	case u.Scheme == "http" || u.Scheme == "https":
		u.User = nil
		return strings.TrimRight(u.String(), "/"), key, nil
	}
	return "", "", bad
}

// client does not follow redirects, which could carry the key and the conversation elsewhere.
var client = &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

// Stream posts body as JSON to path and yields the data of each server-sent event. The
// request stops when the loop ends.
func (a API) Stream(ctx context.Context, path string, header http.Header, body any) iter.Seq2[jsontext.Value, error] {
	return func(yield func(jsontext.Value, error) bool) {
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()
		payload, err := json.Marshal(body, json.Deterministic(true)) // the same prefix hits the cache of the provider
		if err != nil {
			yield(nil, fmt.Errorf("ai: encode the request for %s: %w", a.Name, err))
			return
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.Base+path, bytes.NewReader(payload))
		if err != nil {
			yield(nil, &ai.Error{Kind: ai.ErrRejected, Detail: "build the request for " + a.Name})
			return
		}
		req.Header = header.Clone()
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "text/event-stream")
		resp, err := client.Do(req)
		if err != nil {
			yield(nil, a.lost(ctx, err))
			return
		}
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode != http.StatusOK {
			answer, _ := io.ReadAll(io.LimitReader(resp.Body, maxError))
			yield(nil, a.failure(resp.StatusCode, resp.Header.Get("Retry-After"), answer))
			return
		}
		for data, err := range events(resp.Body) {
			if err != nil {
				yield(nil, a.lost(ctx, err))
				return
			}
			if !data.IsValid() {
				yield(nil, &ai.Error{Detail: a.Name + " sent an event that is not JSON"})
				return
			}
			if !yield(data, nil) {
				return
			}
		}
	}
}

// events yields the data of the events of r, without the [DONE] of OpenAI.
func events(r io.Reader) iter.Seq2[jsontext.Value, error] {
	return func(yield func(jsontext.Value, error) bool) {
		lines := bufio.NewScanner(r)
		lines.Buffer(make([]byte, 0, 4<<10), maxEvent)
		var data []byte
		flush := func() bool {
			event := bytes.TrimSpace(data)
			data = nil
			return len(event) == 0 || string(event) == "[DONE]" || yield(event, nil)
		}
		for lines.Scan() {
			line := lines.Bytes()
			if len(line) == 0 {
				if !flush() {
					return
				}
				continue
			}
			if value, ok := bytes.CutPrefix(line, []byte("data:")); ok {
				if len(data)+len(value) > maxEvent {
					yield(nil, bufio.ErrTooLong)
					return
				}
				data = append(append(data, value...), '\n')
			}
		}
		if err := lines.Err(); err != nil {
			yield(nil, err)
			return
		}
		flush()
	}
}

// lost is the failure of a request without an answer.
func (a API) lost(ctx context.Context, err error) error {
	if errors.Is(ctx.Err(), context.Canceled) {
		return ctx.Err()
	}
	// The *url.Error names the endpoint, which can be internal.
	if e, ok := errors.AsType[*url.Error](err); ok {
		err = e.Err
	}
	return &ai.Error{Detail: a.Name + " did not answer: " + err.Error(), Err: err}
}

// Problem is the error object of a provider.
type Problem struct {
	Type    string `json:"type"`
	Code    any    `json:"code"`
	Message string `json:"message"`
	// Details are those of Google, whose answer to a wrong key is a 400.
	Details jsontext.Value `json:"details"`
}

// failure is the error of an answer other than 200.
func (a API) failure(status int, wait string, body []byte) error {
	var answer struct {
		Error jsontext.Value `json:"error"`
	}
	var p Problem
	var list []jsontext.Value
	if json.Unmarshal(body, &list) == nil && len(list) > 0 { // Google wraps some answers in an array
		body = list[0]
	}
	_ = json.Unmarshal(body, &answer)
	if json.Unmarshal(answer.Error, &p) != nil {
		_ = json.Unmarshal(answer.Error, &p.Message) // some servers send only a text
	}
	e := a.Failed(status, p)
	if errors.Is(e.Kind, ai.ErrRateLimited) || e.Kind == nil {
		e.Wait = retryAfter(wait)
	}
	return e
}

// Failed is the error of p with an HTTP status, or 0 for one that came in a stream.
func (a API) Failed(status int, p Problem) *ai.Error {
	code, _ := p.Code.(string)
	detail := a.Name + " failed"
	if status != 0 {
		detail += fmt.Sprintf(": HTTP %d", status)
	}
	for _, s := range []string{p.Type, code, p.Message} {
		if s != "" {
			detail += ": " + s
		}
	}
	if a.Key != "" {
		detail = strings.ReplaceAll(detail, a.Key, "[key]")
	}
	if len(detail) > maxDetail {
		detail = strings.ToValidUTF8(detail[:maxDetail], "") + "..."
	}
	e := &ai.Error{Detail: detail}
	is := func(names ...string) bool {
		for _, n := range names {
			if n == p.Type || n == code {
				return true
			}
		}
		return false
	}
	switch {
	case status == http.StatusUnauthorized || status == http.StatusForbidden || status == http.StatusPaymentRequired,
		is("authentication_error", "permission_error", "billing_error", "invalid_api_key", "authentication", "permission_denied", "payment_required"),
		is(a.NoCredit...), bytes.Contains(p.Details, []byte(`"API_KEY_INVALID"`)):
		e.Kind = ai.ErrUnauthorized
	case status == http.StatusTooManyRequests, is("rate_limit_error", "rate_limit_exceeded", "too_many_requests", "quota_exceeded"):
		e.Kind = ai.ErrRateLimited
	case status >= 300 && status < 500 && status != http.StatusRequestTimeout && status != http.StatusConflict,
		is("invalid_request_error", "not_found_error", "request_too_large", "invalid_prompt",
			"invalid_request", "failed_precondition", "parameter_unknown", "out_of_range", "not_found", "model_not_found"):
		e.Kind = ai.ErrRejected
	}
	return e
}

// retryAfter reads a Retry-After header, in seconds or as a date.
func retryAfter(v string) time.Duration {
	n, err := strconv.ParseUint(strings.TrimSpace(v), 10, 64)
	switch {
	case err == nil:
		return time.Duration(min(n, uint64(maxRetryAfter/time.Second))) * time.Second
	case errors.Is(err, strconv.ErrRange):
		return maxRetryAfter
	}
	if at, err := http.ParseTime(v); err == nil {
		return min(max(time.Until(at), 0), maxRetryAfter)
	}
	return 0
}
