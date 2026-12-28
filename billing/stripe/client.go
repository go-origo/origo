package stripe

import (
	"context"
	"crypto/rand"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	mathrand "math/rand/v2"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/go-origo/origo/billing"
)

const (
	// apiVersion pins the shape of the answers, whatever the default of the account is.
	apiVersion = "2026-12-16.endive"
	apiURL     = "https://api.stripe.com"
	// attempts and firstWait say how often a call is sent, and the wait before the second time.
	attempts  = 3
	firstWait = 300 * time.Millisecond
	// timeout bounds one attempt.
	timeout = 20 * time.Second
	maxBody = 16 << 20
	// pageSize is the most that Stripe returns at once, and maxPages the most that a list reads.
	pageSize, maxPages = 100, 5
)

type client struct {
	http *http.Client
	key  string
	url  string
	wait time.Duration
}

func newClient(key string) client {
	return client{
		http: &http.Client{
			Timeout: timeout,
			// Stripe does not redirect, and the key goes nowhere else.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		key: key, url: apiURL, wait: firstWait,
	}
}

func (c *client) get(ctx context.Context, path string, form url.Values, out any) error {
	if len(form) > 0 {
		path += "?" + form.Encode()
	}
	return c.do(ctx, http.MethodGet, path, nil, out)
}

func (c *client) post(ctx context.Context, path string, form url.Values, out any) error {
	return c.do(ctx, http.MethodPost, path, form, out)
}

// do sends a call and decodes the answer into out, unless out is nil. Every attempt of a POST
// has the same idempotency key.
func (c *client) do(ctx context.Context, method, path string, form url.Values, out any) error {
	key, body, wait := rand.Text(), form.Encode(), c.wait
	for left := attempts - 1; ; left-- {
		retry, err := c.attempt(ctx, method, path, key, body, out)
		if !retry || left == 0 {
			return err
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(wait + mathrand.N(wait)): //nolint:gosec // G404: only spreads the calls
			wait *= 2
		}
	}
}

func (c *client) attempt(ctx context.Context, method, path, key, body string, out any) (retry bool, err error) {
	req, err := http.NewRequestWithContext(ctx, method, c.url+path, strings.NewReader(body)) //nolint:gosec // G704: the host is a constant, and IDs are escaped
	if err != nil {
		return false, errors.New("stripe: the call has a value that no URL can have")
	}
	req.Header.Set("Authorization", "Bearer "+c.key)
	req.Header.Set("Stripe-Version", apiVersion)
	req.Header.Set("User-Agent", "origo-billing-stripe")
	if method == http.MethodPost {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Idempotency-Key", key)
	}
	resp, err := c.http.Do(req) //nolint:gosec // G704: as above
	if err != nil {
		return false, unreachable(ctx, err)
	}
	defer func() { _ = resp.Body.Close() }()
	answer, err := io.ReadAll(io.LimitReader(resp.Body, maxBody))
	if err != nil {
		return false, unreachable(ctx, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		e := apiError(resp, answer)
		return e.busy() && resp.Header.Get("Stripe-Should-Retry") != "false", e
	}
	if out != nil && json.Unmarshal(answer, out) != nil { // the error could quote the answer
		return false, errors.New("stripe: the answer of Stripe is not the expected JSON")
	}
	return false, nil
}

// unreachable is the error of a call without an answer. A timeout of ctx is the caller's own.
func unreachable(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if e, ok := errors.AsType[*url.Error](err); ok {
		err = e.Err // without the URL, which names the customer
	}
	return fmt.Errorf("stripe: no answer: %s (%w)", err.Error(), billing.ErrUnavailable)
}

// APIError is an answer of Stripe that is not a success. Look up the RequestID in the Dashboard
// for the whole story: Stripe's message is left out, since it can quote the request.
//
// It wraps billing.ErrUnavailable when Stripe is busy or broken, and billing.ErrPaymentDeclined
// for a declined card. Any other is a mistake in the configuration or in the call, such as a key
// that Stripe does not accept, and clients see an internal error.
type APIError struct {
	// Status is the HTTP status.
	Status int
	// Type and Code are Stripe's, such as invalid_request_error and resource_missing, or empty.
	Type, Code string
	// Param is the field of the call that is wrong, or empty.
	Param string
	// RequestID identifies the call at Stripe.
	RequestID string
}

// Error describes the answer without quoting the call.
func (e *APIError) Error() string {
	s := "stripe: " + strconv.Itoa(e.Status)
	switch e.Status {
	case http.StatusUnauthorized:
		s += ": Stripe does not accept the key of BILLING_URL"
	case http.StatusForbidden:
		s += ": the key of BILLING_URL lacks a permission for this call"
	}
	if noCustomer(e) {
		s += ": " + unknownCustomer
	}
	for _, field := range [...]struct{ name, value string }{
		{"type", e.Type}, {"code", e.Code}, {"param", e.Param}, {"request", e.RequestID},
	} {
		if field.value != "" {
			s += " " + field.name + "=" + field.value
		}
	}
	return s
}

// Unwrap returns the error of origo/billing that clients see, or nil.
func (e *APIError) Unwrap() error {
	switch {
	case e.busy(), e.Status == http.StatusFailedDependency:
		return billing.ErrUnavailable
	case e.Status == http.StatusPaymentRequired:
		return billing.ErrPaymentDeclined
	}
	return nil
}

// busy reports whether the same call may succeed later: another call holds the object or the
// idempotency key, there are too many calls, or Stripe has a problem.
func (e *APIError) busy() bool {
	return e.Status == http.StatusConflict || e.Status == http.StatusTooManyRequests || e.Status >= 500
}

// safe is what the names of Stripe look like. Anything else could be from the request.
var safe = regexp.MustCompile(`^[A-Za-z0-9_.\[\]-]{1,200}$`)

func apiError(resp *http.Response, answer []byte) *APIError {
	var body struct {
		Error struct {
			Type  string `json:"type"`
			Code  string `json:"code"`
			Param string `json:"param"`
		} `json:"error"`
	}
	_ = json.Unmarshal(answer, &body) // a proxy can answer without JSON
	e := &APIError{
		Status: resp.StatusCode, Type: body.Error.Type, Code: body.Error.Code, Param: body.Error.Param,
		RequestID: resp.Header.Get("Request-Id"),
	}
	for _, s := range []*string{&e.Type, &e.Code, &e.Param, &e.RequestID} {
		if !safe.MatchString(*s) {
			*s = ""
		}
	}
	return e
}

const (
	resourceMissing = "resource_missing"
	unknownCustomer = "the account or the mode of the key does not know the customer in billing_customers, see the documentation of billing/stripe"
)

// missing reports whether Stripe does not know the object of the call.
func missing(err error) bool {
	e, ok := errors.AsType[*APIError](err)
	return ok && e.Code == resourceMissing
}

// noCustomer reports whether the object that Stripe does not know is the customer of the call.
func noCustomer(err error) bool {
	e, ok := errors.AsType[*APIError](err)
	return ok && e.Code == resourceMissing && e.Param == "customer"
}

// gone returns nil if the customer was deleted at Stripe, and otherwise err, with which a list
// refused the customer. The one of another account or mode is not gone: with no subscriptions
// here, the app would delete those it has.
func (c *client) gone(ctx context.Context, customerID string, err error) error {
	var customer struct {
		Deleted bool `json:"deleted"`
	}
	if e := c.get(ctx, customerPath(customerID), nil, &customer); e != nil && !missing(e) {
		return e
	}
	if customer.Deleted {
		return nil
	}
	return err
}

// all returns the newest objects of a customer, at most pageSize*maxPages, or none for a customer
// deleted at Stripe.
func all[T any](ctx context.Context, c *client, path, customerID string, form url.Values, id func(T) string) ([]T, error) {
	form.Set("customer", customerID)
	form.Set("limit", strconv.Itoa(pageSize))
	var list []T
	for range maxPages {
		var page struct {
			Data    []T  `json:"data"`
			HasMore bool `json:"has_more"`
		}
		if err := c.get(ctx, path, form, &page); noCustomer(err) {
			return nil, c.gone(ctx, customerID, err)
		} else if err != nil {
			return nil, err
		}
		list = append(list, page.Data...)
		if !page.HasMore || len(page.Data) == 0 {
			break
		}
		form.Set("starting_after", id(page.Data[len(page.Data)-1]))
	}
	return list, nil
}
