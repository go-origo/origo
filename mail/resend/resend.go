// Package resend is the Resend (https://resend.com) driver of origo/mail: it
// sends each message with one POST /emails request on net/http, with no
// third-party dependency, so it lives in the mail module itself.
//
// Register the driver in bootstrap; the URL selects it:
//
//	origo.Section[mail.Config](cfg).Drivers = []mail.Driver{resend.Driver}
//
//	MAIL_URL=resend://re_xxxxxxxx
//
// The URL is the API key after resend://. The longer resend://API_KEY@default
// also takes a key that does not start with "re_" or has reserved characters,
// percent-encoded. Named mailers use MAIL_<NAME>_URL the same way. Errors never
// quote the URL or the key.
//
// Message.Metadata entries become Resend tags (name and value), and each of
// Message.Tags becomes a tag whose value is "true": both are limited to ASCII
// letters, digits, "_" and "-", at most 256 bytes. A message needs at least
// one To recipient (at most 50). Inline attachments with a ContentID are sent
// with content_id for cid: references.
//
// A message outside these limits fails before any request with a *mail.Error
// of kind mail.ErrDelivery that matches mail.ErrRejected, not
// mail.ErrInvalidMessage, so a failover mailer still tries its next mailer.
//
// Failed sends return a *mail.Error of kind mail.ErrDelivery that also matches
// mail.ErrUnauthorized, mail.ErrRateLimited, mail.ErrIdempotencyConflict or
// mail.ErrRejected, and wraps an *APIError with the status, error name and
// Retry-After, for which the queue puts off a message of mail.Queue without using up an
// attempt. Sends are never retried here. Each carries Message.ID as its
// Idempotency-Key, which a message of mail.Queue keeps when the queue tries it
// again, so Resend delivers it once; set the ID, or pass WithIdempotencyKey, to
// make a retry of your own safe. A 409 idempotency conflict matches
// mail.ErrIdempotencyConflict, which failover never passes to another mailer,
// since the send holding the key may still deliver the email.
package resend

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json/v2"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/go-origo/origo/mail"
	"github.com/go-origo/origo/mail/internal/api"
)

// Name is the URL scheme, and the MAIL_DRIVER value, that selects the driver.
const Name = "resend"

// DefaultBaseURL is the Resend API the transport calls.
const DefaultBaseURL = "https://api.resend.com"

const (
	maxTo          = 50
	maxTagLen      = 256
	maxIdempotency = 256
	maxRetryAfter  = 24 * time.Hour
)

// Driver connects origo/mail to Resend. Register it in mail.Config.Drivers.
var Driver = mail.Driver{Name: Name, Open: open, Validate: validateURL}

// Option configures NewTransport.
type Option func(*Transport)

// WithHTTPClient sends requests with c instead of a default http.Client. The
// send ctx (with mail.Config.Timeout) bounds each request either way. Redirects
// are not followed unless c sets CheckRedirect.
func WithHTTPClient(c *http.Client) Option {
	return func(t *Transport) { t.client = c }
}

// WithBaseURL sends requests to baseURL instead of DefaultBaseURL, such as an
// httptest server in tests. It must be an http or https URL without a query.
func WithBaseURL(baseURL string) Option {
	return func(t *Transport) { t.baseURL = baseURL }
}

// Transport is a mail.Transport that delivers through the Resend API.
type Transport struct {
	apiKey  string
	client  *http.Client
	baseURL string
	api     *api.Client
}

var _ mail.Transport = (*Transport)(nil)

// NewTransport returns a Transport authenticating with apiKey, for
// mail.Config.Transport or MailerConfig.Transport.
func NewTransport(apiKey string, opts ...Option) (*Transport, error) {
	if err := api.CheckKey(Name, "API key", apiKey); err != nil {
		return nil, err
	}
	t := &Transport{apiKey: apiKey, baseURL: DefaultBaseURL}
	for _, opt := range opts {
		opt(t)
	}
	c, err := api.New(Name, "Resend", t.client, t.baseURL, "/emails")
	if err != nil {
		return nil, err
	}
	t.api = c
	return t, nil
}

func parseURL(rawURL string) (string, error) {
	u, err := url.Parse(rawURL)
	if err != nil || !strings.EqualFold(u.Scheme, Name) || u.Opaque != "" {
		return "", errors.New("resend: invalid URL: use resend://API_KEY")
	}
	if u.User == nil && strings.HasPrefix(u.Host, "re_") && !strings.Contains(u.Host, ":") {
		u.User, u.Host = url.User(u.Host), ""
	}
	if u.User == nil {
		return "", errors.New("resend: URL has no API key: use resend://API_KEY, or resend://API_KEY@default for a key that does not start with re_")
	}
	if _, hasPassword := u.User.Password(); hasPassword {
		return "", errors.New("resend: URL must carry only the API key, as resend://API_KEY")
	}
	if h := u.Host; h != "" && h != "default" {
		return "", errors.New(`resend: URL host must be "default"`)
	}
	if (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
		return "", errors.New("resend: URL takes no path, query or fragment: use resend://API_KEY@default, with the key percent-encoded")
	}
	key := u.User.Username()
	if err := api.CheckKey(Name, "API key", key); err != nil {
		return "", err
	}
	return key, nil
}

func validateURL(rawURL string) error {
	_, err := parseURL(rawURL)
	return err
}

func open(rawURL string) (mail.Transport, error) {
	key, err := parseURL(rawURL)
	if err != nil {
		return nil, err
	}
	return NewTransport(key)
}

type idempotencyKey struct{}

// WithIdempotencyKey returns a ctx whose sends carry key, instead of Message.ID,
// as Resend's Idempotency-Key header (at most 256 bytes, kept for 24 hours), so that
// retrying a send that may have succeeded delivers the email once:
//
//	err := mail.To(user).Send(resend.WithIdempotencyKey(ctx, "welcome/"+user.ID), Welcome{})
//
// Other transports ignore it, and so does mail.Queue, whose message is sent with
// another ctx: set Message.ID there.
func WithIdempotencyKey(ctx context.Context, key string) context.Context {
	return context.WithValue(ctx, idempotencyKey{}, key)
}

type tag struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

type attachment struct {
	Filename    string `json:"filename"`
	Content     string `json:"content"`
	ContentType string `json:"content_type,omitempty"`
	ContentID   string `json:"content_id,omitempty"`
}

type payload struct {
	From        string            `json:"from"`
	To          []string          `json:"to"`
	Cc          []string          `json:"cc,omitempty"`
	Bcc         []string          `json:"bcc,omitempty"`
	ReplyTo     []string          `json:"reply_to,omitempty"`
	Subject     string            `json:"subject"`
	HTML        string            `json:"html,omitempty"`
	Text        string            `json:"text,omitempty"`
	Headers     map[string]string `json:"headers,omitempty"`
	Attachments []attachment      `json:"attachments,omitempty"`
	Tags        []tag             `json:"tags,omitempty"`
}

func invalid(detail string) error {
	return &mail.Error{Kind: mail.ErrInvalidMessage, Mailer: Name, Op: "send", Detail: detail}
}

func validTag(s string) bool {
	if s == "" || len(s) > maxTagLen {
		return false
	}
	for i := range len(s) {
		c := s[i]
		if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (c < '0' || c > '9') && c != '_' && c != '-' {
			return false
		}
	}
	return true
}

func tags(msg mail.Message) ([]tag, error) {
	out := make([]tag, 0, len(msg.Metadata)+len(msg.Tags))
	for _, k := range slices.Sorted(maps.Keys(msg.Metadata)) {
		if !validTag(k) || !validTag(msg.Metadata[k]) {
			return nil, api.Unsupported(Name, "metadata keys and values must be 1-256 ASCII letters, digits, _ or -")
		}
		out = append(out, tag{Name: k, Value: msg.Metadata[k]})
	}
	for _, t := range msg.Tags {
		if !validTag(t) {
			return nil, api.Unsupported(Name, "tags must be 1-256 ASCII letters, digits, _ or -")
		}
		if _, dup := msg.Metadata[t]; dup || slices.ContainsFunc(out, func(x tag) bool { return x.Name == t }) {
			continue
		}
		out = append(out, tag{Name: t, Value: "true"})
	}
	return out, nil
}

func buildPayload(msg mail.Message) (payload, error) {
	if len(msg.To) == 0 {
		return payload{}, api.Unsupported(Name, "Resend requires at least one To recipient")
	}
	if len(msg.To) > maxTo {
		return payload{}, api.Unsupported(Name, fmt.Sprintf("Resend accepts at most %d To recipients", maxTo))
	}
	tg, err := tags(msg)
	if err != nil {
		return payload{}, err
	}
	p := payload{
		From:    api.Address(msg.From),
		To:      api.Addresses(msg.To),
		Cc:      api.Addresses(msg.Cc),
		Bcc:     api.Addresses(msg.Bcc),
		ReplyTo: api.Addresses(msg.ReplyTo),
		Subject: msg.Subject,
		HTML:    msg.HTML,
		Text:    msg.Text,
		Headers: msg.Headers,
		Tags:    tg,
	}
	for _, a := range msg.Attachments {
		att := attachment{
			Filename:    a.Filename,
			Content:     base64.StdEncoding.EncodeToString(a.Data),
			ContentType: a.ContentType,
		}
		if a.ContentID != "" {
			att.ContentID = strings.Trim(a.ContentID, "<>")
		}
		p.Attachments = append(p.Attachments, att)
	}
	return p, nil
}

// Send delivers msg with one POST /emails request.
func (t *Transport) Send(ctx context.Context, msg mail.Message) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	p, err := buildPayload(msg)
	if err != nil {
		return err
	}
	header := http.Header{"Authorization": {"Bearer " + t.apiKey}}
	key, _ := ctx.Value(idempotencyKey{}).(string)
	if key = cmp.Or(key, msg.ID); key != "" {
		if len(key) > maxIdempotency || strings.ContainsFunc(key, func(r rune) bool { return r < ' ' || r == 0x7f }) {
			return invalid("idempotency key must be at most 256 bytes without control characters")
		}
		header.Set("Idempotency-Key", key)
	}
	resp, err := t.api.Post(ctx, header, p)
	if err != nil || resp.OK() {
		return err
	}
	apiErr := t.apiError(resp)
	return &mail.Error{Kind: mail.ErrDelivery, Mailer: Name, Op: "send", Detail: apiErr.detail(), Err: apiErr, Wait: apiErr.RetryAfter}
}

// APIError is a non-2xx Resend response. It unwraps to the matching
// mail.ErrUnauthorized, mail.ErrRateLimited, mail.ErrIdempotencyConflict or
// mail.ErrRejected; a 5xx, a 408 and any other 409, which a retry may fix, unwrap to
// nothing but the mail.ErrDelivery of the enclosing *mail.Error.
type APIError struct {
	// StatusCode is the HTTP status.
	StatusCode int
	// Name is Resend's error name, such as "validation_error", or "".
	Name string
	// Message is Resend's error message, without control characters, cut to
	// 300 bytes and with the API key redacted. It may quote an email address,
	// so Error leaves it out.
	Message string
	// RetryAfter is the Retry-After delay of a 429 response, at most
	// maxRetryAfter (24 hours), or 0.
	RetryAfter time.Duration
}

// Error describes the response without Message.
func (e *APIError) Error() string {
	s := "resend: API error " + strconv.Itoa(e.StatusCode)
	if e.Name != "" {
		s += " (" + e.Name + ")"
	}
	return s
}

// Unwrap returns the mail error category of the response, or nil.
func (e *APIError) Unwrap() error {
	switch e.Name {
	case "missing_api_key", "invalid_api_key", "restricted_api_key", "suspended_api_key", "invalid_permission":
		return mail.ErrUnauthorized
	case "rate_limit_exceeded", "daily_quota_exceeded", "monthly_quota_exceeded", "email_above_quota":
		return mail.ErrRateLimited
	case "concurrent_idempotent_requests", "invalid_idempotent_request":
		return mail.ErrIdempotencyConflict
	}
	switch {
	case e.StatusCode == http.StatusUnauthorized:
		return mail.ErrUnauthorized
	case e.StatusCode == http.StatusTooManyRequests:
		return mail.ErrRateLimited
	case e.StatusCode >= 400 && e.StatusCode < 500 && e.StatusCode != http.StatusRequestTimeout && e.StatusCode != http.StatusConflict:
		return mail.ErrRejected
	}
	return nil
}

func (e *APIError) detail() string {
	switch kind := e.Unwrap(); {
	case errors.Is(kind, mail.ErrUnauthorized):
		return "Resend rejected the API key (" + e.status() + ")"
	case errors.Is(kind, mail.ErrRateLimited):
		return "Resend rate limit or quota exceeded (" + e.status() + ")"
	case errors.Is(kind, mail.ErrIdempotencyConflict):
		return "Resend idempotency key conflict (" + e.status() + ")"
	}
	d := "Resend API error (" + e.status() + ")"
	if e.Message != "" {
		d += ": " + e.Message
	}
	return d
}

func (e *APIError) status() string {
	if e.Name == "" {
		return strconv.Itoa(e.StatusCode)
	}
	return strconv.Itoa(e.StatusCode) + " " + e.Name
}

func (t *Transport) apiError(resp *api.Response) *APIError {
	e := &APIError{StatusCode: resp.Status, RetryAfter: retryAfter(resp.Header.Get("Retry-After"))}
	var body struct {
		Name    string `json:"name"`
		Message string `json:"message"`
	}
	if json.Unmarshal(resp.Body, &body) == nil {
		if validTag(body.Name) {
			e.Name = body.Name
		}
		e.Message = api.Clean(body.Message, t.apiKey)
	}
	return e
}

func retryAfter(v string) time.Duration {
	if v == "" {
		return 0
	}
	// The header is untrusted: cap it, so a huge value cannot overflow into
	// a negative delay that a caller would retry at once.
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
