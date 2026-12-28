// Package post sends the requests of the slack and webhook channels.
package post

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/safehttp"
	"github.com/go-origo/origo/notification"
	"github.com/go-origo/origo/notification/internal/seam"
)

const (
	maxResponseBody = 64 << 10
	maxRetryAfter   = 24 * time.Hour
	maxReason       = 200
)

// URL is where a channel posts, or notification.DefaultRoute, so that the queue does not
// store the configured one.
type URL string

// Validate is called before anything is sent, and again by the worker.
func (u URL) Validate(ctx context.Context) error {
	_, _, err := u.resolve(ctx)
	return err
}

func (u URL) resolve(ctx context.Context) (seam.State, string, error) {
	st, err := seam.From(ctx)
	if err != nil {
		return st, "", err
	}
	target := string(u)
	if u == notification.DefaultRoute {
		name := notification.DeliveryOf(ctx).Channel
		if target = st.Defaults[name]; target == "" {
			return st, "", invalid("NOTIFICATION_" + strings.ToUpper(name) + "_URL is not set")
		}
	}
	if err := seam.CheckURL(target, st.AllowPrivate); err != nil {
		return st, "", invalid(err.Error())
	}
	return st, target, nil
}

func invalid(detail string) error {
	return &notification.Error{Kind: notification.ErrInvalid, Detail: detail}
}

// JSON posts body to u. With reason, the error has the start of the answer.
func JSON(ctx context.Context, u URL, headers map[string]string, body []byte, reason bool) error {
	st, target, err := u.resolve(ctx)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, st.Timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(body))
	if err != nil {
		return invalid("build the request")
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "origo-notification")
	req.Header.Set("Idempotency-Key", notification.DeliveryOf(ctx).ID)
	for name, value := range headers {
		req.Header.Set(name, value)
	}
	resp, err := st.Client.Do(req)
	switch {
	case errors.Is(err, safehttp.ErrAddress):
		return invalid(seam.ErrPrivate.Error())
	case errors.Is(err, safehttp.ErrURL), errors.Is(err, safehttp.ErrPort), errors.Is(err, safehttp.ErrName):
		return invalid(err.Error())
	case err != nil:
		return &notification.Error{Kind: notification.ErrDelivery, Detail: "the request failed", Err: err}
	}
	defer func() { _ = resp.Body.Close() }()
	answer, _ := io.ReadAll(io.LimitReader(resp.Body, maxResponseBody))
	if !reason {
		answer = nil
	}
	return check(resp, answer, core.Now(ctx))
}

func check(resp *http.Response, answer []byte, now time.Time) error {
	code := resp.StatusCode
	if code >= 200 && code < 300 {
		return nil
	}
	e := &notification.Error{Kind: notification.ErrDelivery, Detail: "the receiver answered " + strconv.Itoa(code)}
	if len(answer) > 0 {
		e.Detail += " " + strconv.Quote(string(answer[:min(len(answer), maxReason)]))
	}
	switch {
	case code == http.StatusTooManyRequests:
		e.Kind, e.Wait = notification.ErrRateLimited, retryAfter(resp.Header.Get("Retry-After"), now)
	case code == http.StatusRequestTimeout, code == http.StatusTooEarly,
		code == http.StatusConflict: // an earlier try with the same Idempotency-Key is still running
	case code < 500:
		e.Kind = notification.ErrRejected
	}
	return e
}

// retryAfter parses the header, in seconds or as a date relative to now, and returns 0
// without a usable one.
func retryAfter(header string, now time.Time) time.Duration {
	header = strings.TrimSpace(header)
	if n, err := strconv.ParseUint(header, 10, 64); err == nil || errors.Is(err, strconv.ErrRange) {
		return time.Duration(min(n, uint64(maxRetryAfter/time.Second))) * time.Second
	}
	if t, err := http.ParseTime(header); err == nil {
		return min(max(t.Sub(now), 0), maxRetryAfter)
	}
	return 0
}
