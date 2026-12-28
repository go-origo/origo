// Package postmark is the Postmark (https://postmarkapp.com) driver of
// origo/mail: it sends each message with one POST /email request on net/http,
// with no third-party dependency, so it lives in the mail module itself.
//
// Register the driver in bootstrap; the URL selects it:
//
//	origo.Section[mail.Config](cfg).Drivers = []mail.Driver{postmark.Driver}
//
//	MAIL_URL=postmark://SERVER_TOKEN
//
// The URL is the token of a Postmark server, not that of the account. Messages go
// to its message stream "outbound", the one for transactional email, or to the one
// that the URL names. Give a broadcast stream a named mailer, for
// mail.Use("news"):
//
//	MAIL_MAILERS=news
//	MAIL_NEWS_URL=postmark://SERVER_TOKEN?stream=broadcast
//
// With the token POSTMARK_API_TEST Postmark checks each request and sends
// nothing. Errors never quote the URL or the token.
//
// Postmark takes one tag for each message: the first of Message.Tags is the Tag,
// and each other one a metadata entry whose value is "true", next to those of
// Message.Metadata. An attachment with a ContentID is inline, for cid: references.
//
// Postmark's limits are 50 recipients, To, Cc and Bcc together, a first tag of 1000
// characters, and 10 metadata entries, whose names, and so each tag after the
// first, have at most 20 characters and whose values have at most 80. A message
// outside them fails before any request with a *mail.Error of kind mail.ErrDelivery
// that matches mail.ErrRejected, not mail.ErrInvalidMessage, so a failover mailer
// still tries its next mailer.
//
// Failed sends return a *mail.Error of kind mail.ErrDelivery that also matches
// mail.ErrUnauthorized, mail.ErrRateLimited or mail.ErrRejected, and wraps an
// *APIError with the status and the error code. When all the recipients are inactive,
// after a bounce or a spam complaint, the error also matches mail.ErrSuppressed and a
// failover mailer stops there. When only some are, Postmark accepts the message and
// skips those: Send returns nil and logs a warning without their addresses.
//
// Sends are never retried here. Postmark has no idempotency key, so after a
// timeout or a lost connection nobody knows whether it accepted the message: a
// retry, by mail.Queue or a failover mailer too, may deliver it twice.
package postmark

import (
	"context"
	"encoding/base64"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/go-origo/origo/mail"
	"github.com/go-origo/origo/mail/internal/api"
)

// Name is the URL scheme, and the MAIL_DRIVER value, that selects the driver.
const Name = "postmark"

// DefaultBaseURL is the Postmark API the transport calls.
const DefaultBaseURL = "https://api.postmarkapp.com"

const (
	defaultStream = "outbound"
	maxRecipients = 50
	// The limits of the tag and of the metadata, in characters.
	maxTag           = 1000
	maxMetadata      = 10
	maxMetadataName  = 20
	maxMetadataValue = 80
	// codeBadToken is Postmark's error code for a token it does not know.
	codeBadToken = 10
	// codeInactive is its error code when every recipient is inactive.
	codeInactive = 406
)

// Driver connects origo/mail to Postmark. Register it in mail.Config.Drivers.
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

// Transport is a mail.Transport that delivers through the Postmark API.
type Transport struct {
	token   string
	stream  string
	client  *http.Client
	baseURL string
	api     *api.Client
}

var _ mail.Transport = (*Transport)(nil)

// NewTransport returns a Transport authenticating with the server token, for
// mail.Config.Transport or MailerConfig.Transport. It sends to the message
// stream "outbound".
func NewTransport(token string, opts ...Option) (*Transport, error) {
	if err := api.CheckKey(Name, "server token", token); err != nil {
		return nil, err
	}
	t := &Transport{token: token, stream: defaultStream, baseURL: DefaultBaseURL}
	for _, opt := range opts {
		opt(t)
	}
	c, err := api.New(Name, "Postmark", t.client, t.baseURL, "/email")
	if err != nil {
		return nil, err
	}
	t.api = c
	return t, nil
}

func parseURL(rawURL string) (token, stream string, err error) {
	u, err := url.Parse(rawURL)
	if err != nil || !strings.EqualFold(u.Scheme, Name) || u.Opaque != "" {
		return "", "", errors.New("postmark: invalid URL: use postmark://SERVER_TOKEN")
	}
	if u.User != nil || strings.Contains(u.Host, ":") || (u.Path != "" && u.Path != "/") || u.Fragment != "" {
		return "", "", errors.New("postmark: URL takes only the server token and a stream: use postmark://SERVER_TOKEN or postmark://SERVER_TOKEN?stream=STREAM")
	}
	if err := api.CheckKey(Name, "server token", u.Host); err != nil {
		return "", "", err
	}
	q, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		return "", "", errors.New("postmark: invalid query string")
	}
	stream = defaultStream
	for k, vals := range q {
		if k != "stream" {
			return "", "", errors.New("postmark: unknown query parameter (supported: stream)")
		}
		if len(vals) > 1 || vals[0] == "" {
			return "", "", errors.New("postmark: stream must name one message stream")
		}
		stream = vals[0]
	}
	return u.Host, stream, nil
}

func validateURL(rawURL string) error {
	_, _, err := parseURL(rawURL)
	return err
}

func open(rawURL string) (mail.Transport, error) {
	token, stream, err := parseURL(rawURL)
	if err != nil {
		return nil, err
	}
	return NewTransport(token, func(t *Transport) { t.stream = stream })
}

type header struct {
	Name  string
	Value string
}

type attachment struct {
	Name        string
	Content     string
	ContentType string
	ContentID   string `json:",omitzero"`
}

type payload struct {
	From          string
	To            string            `json:",omitzero"`
	Cc            string            `json:",omitzero"`
	Bcc           string            `json:",omitzero"`
	ReplyTo       string            `json:",omitzero"`
	Subject       string            `json:",omitzero"`
	HTMLBody      string            `json:"HtmlBody,omitzero"`
	TextBody      string            `json:",omitzero"`
	Tag           string            `json:",omitzero"`
	Metadata      map[string]string `json:",omitempty"`
	Headers       []header          `json:",omitempty"`
	Attachments   []attachment      `json:",omitempty"`
	MessageStream string
}

func addresses(addrs []mail.Address) string {
	return strings.Join(api.Addresses(addrs), ", ")
}

// tags returns the tag of msg and its metadata, with the tags after the first.
// Postmark refuses metadata names that differ only in case.
func tags(msg mail.Message) (tag string, metadata map[string]string, err error) {
	metadata = maps.Clone(msg.Metadata)
	if len(msg.Tags) > 0 {
		tag = msg.Tags[0]
	}
	for _, t := range msg.Tags {
		if t == tag || slices.ContainsFunc(slices.Collect(maps.Keys(metadata)), func(k string) bool { return strings.EqualFold(k, t) }) {
			continue
		}
		if metadata == nil {
			metadata = map[string]string{}
		}
		metadata[t] = "true"
	}
	if utf8.RuneCountInString(tag) > maxTag {
		return "", nil, api.Unsupported(Name, fmt.Sprintf("Postmark accepts a tag of at most %d characters", maxTag))
	}
	if len(metadata) > maxMetadata {
		return "", nil, api.Unsupported(Name, fmt.Sprintf("Postmark accepts at most %d metadata entries, each tag after the first included", maxMetadata))
	}
	for name, value := range metadata {
		if utf8.RuneCountInString(name) > maxMetadataName || utf8.RuneCountInString(value) > maxMetadataValue {
			return "", nil, api.Unsupported(Name, fmt.Sprintf("Postmark accepts metadata names, which each tag after the first is too, of at most %d characters, and values of at most %d", maxMetadataName, maxMetadataValue))
		}
	}
	return tag, metadata, nil
}

func (t *Transport) payload(msg mail.Message) (payload, error) {
	if len(msg.Recipients()) > maxRecipients {
		return payload{}, api.Unsupported(Name, fmt.Sprintf("Postmark accepts at most %d recipients, To, Cc and Bcc together", maxRecipients))
	}
	tag, metadata, err := tags(msg)
	if err != nil {
		return payload{}, err
	}
	p := payload{
		From:          api.Address(msg.From),
		To:            addresses(msg.To),
		Cc:            addresses(msg.Cc),
		Bcc:           addresses(msg.Bcc),
		ReplyTo:       addresses(msg.ReplyTo),
		Subject:       msg.Subject,
		HTMLBody:      msg.HTML,
		TextBody:      msg.Text,
		Tag:           tag,
		Metadata:      metadata,
		MessageStream: t.stream,
	}
	for _, name := range slices.Sorted(maps.Keys(msg.Headers)) {
		p.Headers = append(p.Headers, header{Name: name, Value: msg.Headers[name]})
	}
	for _, a := range msg.Attachments {
		att := attachment{
			Name:        a.Filename,
			Content:     base64.StdEncoding.EncodeToString(a.Data),
			ContentType: a.ContentType,
		}
		if att.ContentType == "" {
			att.ContentType = "application/octet-stream"
		}
		if a.ContentID != "" {
			att.ContentID = "cid:" + strings.Trim(a.ContentID, "<>")
		}
		p.Attachments = append(p.Attachments, att)
	}
	return p, nil
}

// Send delivers msg with one POST /email request.
func (t *Transport) Send(ctx context.Context, msg mail.Message) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	p, err := t.payload(msg)
	if err != nil {
		return err
	}
	resp, err := t.api.Post(ctx, http.Header{"X-Postmark-Server-Token": {t.token}}, p)
	if err != nil {
		return err
	}
	if resp.OK() {
		// Postmark names the recipients it skipped, and the log must not.
		if strings.Contains(t.apiError(resp).Message, "inactive") {
			slog.WarnContext(ctx, "postmark: email skipped inactive recipients, which bounced before or reported an email as spam", "id", msg.ID)
		}
		return nil
	}
	apiErr := t.apiError(resp)
	return &mail.Error{Kind: mail.ErrDelivery, Mailer: Name, Op: "send", Detail: apiErr.detail(), Err: apiErr}
}

// APIError is a non-2xx Postmark response. It unwraps to the matching
// mail.ErrUnauthorized, mail.ErrRateLimited, mail.ErrSuppressed or mail.ErrRejected;
// a 5xx, a 408 and a 409, which a retry may fix, unwrap to nothing but the mail.ErrDelivery of the
// enclosing *mail.Error.
type APIError struct {
	// Status is the HTTP status.
	Status int
	// Code is Postmark's error code, such as 406 for an inactive recipient, or 0.
	Code int
	// Message is Postmark's error message, without control characters, cut to
	// 300 bytes and with the token redacted. It may quote an email address, so
	// Error leaves it out.
	Message string
}

// Error describes the response without Message.
func (e *APIError) Error() string { return "postmark: API error " + e.status() }

// Unwrap returns the mail error category of the response, or nil.
func (e *APIError) Unwrap() error {
	switch {
	case e.Status == http.StatusUnauthorized || e.Code == codeBadToken:
		return mail.ErrUnauthorized
	case e.Status == http.StatusTooManyRequests:
		return mail.ErrRateLimited
	case e.Code == codeInactive:
		return mail.ErrSuppressed
	case e.Status >= 400 && e.Status < 500 && e.Status != http.StatusRequestTimeout && e.Status != http.StatusConflict:
		return mail.ErrRejected
	}
	return nil
}

func (e *APIError) detail() string {
	switch kind := e.Unwrap(); {
	case errors.Is(kind, mail.ErrUnauthorized):
		return "Postmark rejected the server token (" + e.status() + ")"
	case errors.Is(kind, mail.ErrRateLimited):
		return "Postmark rate limit exceeded (" + e.status() + ")"
	}
	d := "Postmark API error (" + e.status() + ")"
	if e.Message != "" {
		d += ": " + e.Message
	}
	return d
}

func (e *APIError) status() string {
	if e.Code == 0 {
		return strconv.Itoa(e.Status)
	}
	return fmt.Sprintf("%d, code %d", e.Status, e.Code)
}

func (t *Transport) apiError(resp *api.Response) *APIError {
	e := &APIError{Status: resp.Status}
	var body struct {
		ErrorCode int
		Message   string
	}
	if json.Unmarshal(resp.Body, &body) == nil {
		e.Code, e.Message = body.ErrorCode, api.Clean(body.Message, t.token)
	}
	return e
}
