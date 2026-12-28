// Package provider holds what the provider drivers of origo/sms share: one POST on net/http
// and the sms errors it ends in.
package provider

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/go-origo/origo/sms"
)

const (
	maxBody       = 64 << 10
	maxRetryAfter = 24 * time.Hour
)

// API describes the API of a provider.
type API struct {
	// Name is that of the provider, such as "Twilio".
	Name string
	// ErrorPage is the address of the documentation of an error code, without the code.
	ErrorPage string
	// CredentialCodes are the error codes about the credentials, besides HTTP 401.
	CredentialCodes []string
	// QueueFullCodes are the error codes of a sender with too many messages waiting, which
	// count as a rate limit whatever their HTTP status.
	QueueFullCodes []string
	// RecipientCodes are the error codes of a number that takes no text messages.
	RecipientCodes []string
	// RetryCodes are the error codes of a 4xx that another attempt may fix.
	RetryCodes []string
	// Idempotent reports that the provider delivers a request sent twice once.
	Idempotent bool
	// ErrorCode finds the error code in the body of an answer.
	ErrorCode func(body []byte) string
}

// client does not follow redirects: a followed 302 turns the POST into a GET, whose 200
// would report a message nobody accepted.
var client = &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

// Post sends body to endpoint, with the header fields of header.
func (a API) Post(ctx context.Context, endpoint string, header http.Header, body []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	var maybeSent atomic.Bool
	maybeSent.Store(true)
	// Without a connection, or when writing to it failed, the provider has no complete
	// request. Any other failure leaves open whether it accepted the message.
	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		GetConn: func(string) { maybeSent.Store(false) },
		GotConn: func(httptrace.GotConnInfo) { maybeSent.Store(true) },
		WroteRequest: func(info httptrace.WroteRequestInfo) {
			if info.Err != nil {
				maybeSent.Store(false)
			}
		},
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return &sms.Error{Kind: sms.ErrDelivery, Detail: "build the request for " + a.Name}
	}
	req.Header = header
	resp, err := client.Do(req)
	if err != nil {
		// The *url.Error names the endpoint, which can hold an account ID.
		if e, ok := errors.AsType[*url.Error](err); ok {
			err = e.Err
		}
		detail := a.Name + " did not answer: " + err.Error()
		if maybeSent.Load() {
			return a.lost(detail, "", err)
		}
		return &sms.Error{Kind: sms.ErrDelivery, Detail: detail, Err: err}
	}
	defer func() { _ = resp.Body.Close() }()
	answer, _ := io.ReadAll(io.LimitReader(resp.Body, maxBody))
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return nil
	}
	return a.failure(resp.StatusCode, resp.Header.Get("Retry-After"), answer)
}

// lost is the failure of a request that the provider may have carried out.
func (a API) lost(detail, code string, err error) error {
	if !a.Idempotent {
		detail += "; the message may have been sent"
		err = errors.Join(sms.ErrUnconfirmed, err)
	}
	return &sms.Error{Kind: sms.ErrDelivery, Detail: detail, Code: code, Err: err}
}

// failure is the error of an answer other than 2xx. It leaves out what the provider wrote,
// which can quote the number or the text.
func (a API) failure(status int, wait string, body []byte) error {
	code := a.ErrorCode(body)
	if code == "" || len(code) > 10 || strings.Trim(code, "0123456789") != "" {
		code = ""
	}
	answer := fmt.Sprintf("HTTP %d", status)
	if code != "" {
		answer += ", error " + code + ", see " + a.ErrorPage + code
	}
	e := &sms.Error{Kind: sms.ErrDelivery, Code: code}
	switch {
	case status == http.StatusUnauthorized || slices.Contains(a.CredentialCodes, code):
		e.Detail, e.Err = a.Name+" refused the credentials: "+answer, sms.ErrUnauthorized
	case status == http.StatusTooManyRequests || slices.Contains(a.QueueFullCodes, code):
		e.Detail, e.Err, e.Wait = a.Name+" limits the rate: "+answer, sms.ErrRateLimited, retryAfter(wait)
	case slices.Contains(a.RecipientCodes, code):
		e.Detail, e.Err = a.Name+" refused the recipient: "+answer, errors.Join(sms.ErrRejected, sms.ErrInvalidNumber)
	case status >= 500 && status != http.StatusServiceUnavailable:
		// A server that failed halfway, or a gateway that lost its answer.
		return a.lost(a.Name+" failed: "+answer, code, nil)
	case status >= 400 && status < 500 && status != http.StatusRequestTimeout && !slices.Contains(a.RetryCodes, code):
		e.Detail, e.Err = a.Name+" refused the message: "+answer, sms.ErrRejected
	default:
		e.Detail = a.Name + " failed: " + answer
	}
	return e
}

// retryAfter reads a Retry-After header, in seconds or as a date. The cap also keeps a huge
// value from overflowing.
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
