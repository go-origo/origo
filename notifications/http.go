package notifications

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/go-origo/origo/core"
)

const (
	maxResponseBody = 64 << 10
	maxRetryAfter   = 24 * time.Hour
	maxSlackBlocks  = 50
	maxSlackReason  = 200
	// In characters, from the reference of Block Kit. maxSlackText is also that of a URL.
	maxSlackText   = 3000
	maxSlackHeader = 150
	maxSlackButton = 75
	// All the markdown blocks of a message together.
	maxSlackMarkdown = 12000
)

// WebhookNotification is a Notification that ChannelWebhook posts to a URL.
type WebhookNotification interface {
	Notification
	ToWebhook(ctx context.Context, notifiable any) (WebhookMessage, error)
}

// WebhookMessage is the request of a webhook.
type WebhookMessage struct {
	// Payload is the body, which must encode as JSON. A jsontext.Value is posted byte for
	// byte, also from a queue: encode the body yourself to sign it, and put the signature
	// in Headers.
	Payload any
	// Headers are added to the request. The queue stores them with the message.
	Headers map[string]string
}

// SlackNotification is a Notification that ChannelSlack posts to a Slack incoming webhook,
// or a compatible one.
type SlackNotification interface {
	Notification
	ToSlack(ctx context.Context, notifiable any) (SlackMessage, error)
}

// SlackMessage is a message for a Slack incoming webhook. Its methods append blocks and
// return a new copy:
//
//	notifications.SlackMessage{Text: "Invoice paid"}.
//		Header("Invoice paid").
//		Section("*" + notifications.EscapeSlack(customer) + "* paid $42").
//		Button("Open", invoiceURL)
type SlackMessage struct {
	// Text is the message, or what notifications show of one with Blocks. It is mrkdwn: pass
	// what users wrote through EscapeSlack.
	Text string `json:"text,omitzero"`
	// Blocks are Block Kit blocks, at most 50.
	Blocks []map[string]any `json:"blocks,omitzero"`
}

func (m SlackMessage) block(b map[string]any) SlackMessage {
	m.Blocks = append(m.Blocks[:len(m.Blocks):len(m.Blocks)], b)
	return m
}

func slackText(kind, text string) map[string]any { return map[string]any{"type": kind, "text": text} }

// Header appends a title in plain text.
func (m SlackMessage) Header(text string) SlackMessage {
	return m.block(map[string]any{"type": "header", "text": slackText("plain_text", text)})
}

// Section appends a paragraph of mrkdwn.
func (m SlackMessage) Section(text string) SlackMessage {
	return m.block(map[string]any{"type": "section", "text": slackText("mrkdwn", text)})
}

// Context appends a line of small mrkdwn.
func (m SlackMessage) Context(text string) SlackMessage {
	return m.block(map[string]any{"type": "context", "elements": []any{slackText("mrkdwn", text)}})
}

// Divider appends a line between blocks.
func (m SlackMessage) Divider() SlackMessage { return m.block(map[string]any{"type": "divider"}) }

// Button appends a button that opens link.
func (m SlackMessage) Button(text, link string) SlackMessage {
	return m.block(map[string]any{"type": "actions", "elements": []any{
		map[string]any{"type": "button", "text": slackText("plain_text", text), "url": link},
	}})
}

var slackEscaper = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;")

// EscapeSlack escapes text for mrkdwn, so that what a user wrote can't mention a channel,
// as <!channel> does, or disguise a link.
func EscapeSlack(text string) string { return slackEscaper.Replace(text) }

// request is the message of the webhook and slack channels.
type request struct {
	// URL is empty for DefaultRoute, so that the queue does not store it.
	URL     string            `json:"url,omitzero"`
	Headers map[string]string `json:"headers,omitzero"`
	// Body is stored in base64: a JSONB column would reorder the keys of a JSON one, and
	// break its signature.
	Body []byte `json:"body"`
}

func prepareWebhook(ctx context.Context, st *state, _ Delivery, to any, n Notification) (request, error) {
	w, ok := n.(WebhookNotification)
	if !ok {
		return request{}, unsupported(n, "ToWebhook")
	}
	u, err := st.urlRoute(ChannelWebhook, to)
	if err != nil {
		return request{}, err
	}
	m, err := w.ToWebhook(ctx, to)
	if err != nil {
		return request{}, err
	}
	for name, value := range m.Headers {
		if !validHeader(name, value) {
			return request{}, invalid("invalid header in the webhook message")
		}
	}
	if raw, ok := m.Payload.(jsontext.Value); ok && len(raw) > 0 {
		if !raw.IsValid() {
			return request{}, invalid("the Payload is not valid JSON")
		}
		return request{u, maps.Clone(m.Headers), bytes.Clone(raw)}, nil
	}
	body, err := toJSON(m.Payload, nil)
	return request{u, maps.Clone(m.Headers), body}, err
}

func prepareSlack(ctx context.Context, st *state, _ Delivery, to any, n Notification) (request, error) {
	s, ok := n.(SlackNotification)
	if !ok {
		return request{}, unsupported(n, "ToSlack")
	}
	u, err := st.urlRoute(ChannelSlack, to)
	if err != nil {
		return request{}, err
	}
	m, err := s.ToSlack(ctx, to)
	if err != nil {
		return request{}, err
	}
	if m.Text == "" && len(m.Blocks) == 0 {
		return request{}, invalid("the Slack message needs a Text or Blocks")
	}
	if len(m.Blocks) > maxSlackBlocks {
		return request{}, invalid(fmt.Sprintf("the Slack message has more than %d blocks", maxSlackBlocks))
	}
	if err := checkSlackLengths(m.Blocks); err != nil {
		return request{}, err
	}
	body, err := toJSON(m, nil)
	return request{URL: u, Body: body}, err
}

// checkSlackLengths refuses the texts for which Slack refuses the whole message, so that it
// fails before it is queued.
func checkSlackLengths(blocks []map[string]any) error {
	check := func(what string, v any, limit int) error {
		if object, ok := v.(map[string]any); ok {
			v = object["text"]
		}
		if s, _ := v.(string); utf8.RuneCountInString(s) > limit {
			return invalid(fmt.Sprintf("the %s of the Slack message is longer than %d characters", what, limit))
		}
		return nil
	}
	markdown := 0
	for _, b := range blocks {
		if b["type"] == "markdown" {
			text, _ := b["text"].(string)
			if markdown += utf8.RuneCountInString(text); markdown > maxSlackMarkdown {
				return invalid(fmt.Sprintf("the markdown blocks of the Slack message are longer than %d characters together", maxSlackMarkdown))
			}
			continue
		}
		limit := maxSlackText
		if b["type"] == "header" {
			limit = maxSlackHeader
		}
		errs := []error{check(fmt.Sprintf("text of a %v block", b["type"]), b["text"], limit)}
		elements, _ := b["elements"].([]any)
		for _, e := range elements {
			e, _ := e.(map[string]any)
			limit := maxSlackText
			if e["type"] == "button" {
				limit = maxSlackButton
			}
			errs = append(errs, check(fmt.Sprintf("text of a %v element", e["type"]), e["text"], limit), check("URL of a button", e["url"], maxSlackText))
		}
		for _, err := range errs {
			if err != nil {
				return err
			}
		}
	}
	return nil
}

func (st *state) defaultURL(channel string) string {
	if channel == ChannelSlack {
		return st.cfg.SlackURL
	}
	return st.cfg.WebhookURL
}

// urlRoute returns the checked URL of a recipient, or "" for DefaultRoute.
func (st *state) urlRoute(channel string, to any) (string, error) {
	r, err := RouteFor(channel, to)
	if err != nil {
		return "", err
	}
	switch r := r.(type) {
	case defaultRoute:
		if st.defaultURL(channel) == "" {
			return "", &Error{Kind: ErrNoRoute, Detail: "NOTIFICATIONS_" + strings.ToUpper(channel) + "_URL is not set"}
		}
		return "", nil
	case string:
		if err := checkURL(r, st.cfg.AllowInsecureURLs); err != nil {
			return "", invalid(err.Error())
		}
		return r, nil
	default:
		return "", invalid(fmt.Sprintf("the route must be a URL string or DefaultRoute, not %T", r))
	}
}

// checkURL never quotes raw.
func checkURL(raw string, insecure bool) error {
	u, err := url.Parse(raw)
	switch {
	case err != nil || u.Hostname() == "" || u.Scheme != "https" && u.Scheme != "http":
		return errors.New("it must be a URL such as https://example.com/hook")
	case u.User != nil:
		return errors.New("the URL must not contain credentials")
	case u.Scheme == "http" && !insecure:
		return errors.New("the URL must use https (NOTIFICATIONS_ALLOW_INSECURE_URLS allows http)")
	}
	if a, err := netip.ParseAddr(u.Hostname()); err == nil && !insecure && !public(a) {
		return errPrivateAddress
	}
	return nil
}

func validHeader(name, value string) bool {
	const chars = "!#$%&'*+-.^_`|~0123456789abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ"
	return name != "" && strings.Trim(name, chars) == "" &&
		!strings.ContainsFunc(value, func(r rune) bool { return r < ' ' && r != '\t' || r == 0x7f })
}

var errPrivateAddress = errors.New("the host is not on a public address (NOTIFICATIONS_ALLOW_INSECURE_URLS allows it)")

// special lists the RFC 6890 non-global prefixes that netip.Addr has no method for:
// shared, documentation, benchmarking, reserved, and translation/tunneling prefixes.
var special = func() []netip.Prefix {
	var out []netip.Prefix
	for _, p := range []string{
		"0.0.0.0/8", "100.64.0.0/10", "192.0.0.0/24", "192.0.2.0/24",
		"192.88.99.0/24", "198.18.0.0/15", "198.51.100.0/24", "203.0.113.0/24", "240.0.0.0/4",
		"::/96", "::ffff:0:0:0/96", "64:ff9b::/96", "64:ff9b:1::/48",
		"100::/64", "2001::/32", "2001:2::/48", "2001:db8::/32", "2002::/16", "fec0::/10",
	} {
		out = append(out, netip.MustParsePrefix(p))
	}
	return out
}()

func public(a netip.Addr) bool {
	a = a.Unmap().WithZone("")
	if !a.IsGlobalUnicast() || a.IsPrivate() {
		return false
	}
	for _, p := range special {
		if p.Contains(a) {
			return false
		}
	}
	return true
}

func newClient(insecure bool) *http.Client {
	dialer := &net.Dialer{Timeout: DefaultTimeout}
	transport := &http.Transport{
		DialContext: dialer.DialContext, ForceAttemptHTTP2: true,
		TLSHandshakeTimeout: DefaultTimeout, IdleConnTimeout: 90 * time.Second, MaxIdleConns: 100,
		MaxResponseHeaderBytes: maxResponseBody,
	}
	if insecure {
		transport.Proxy = http.ProxyFromEnvironment
	} else {
		// Checked on the address of each connection, after DNS, so that no name can point
		// inside the network; proxies are disabled so CONNECT cannot bypass this check.
		dialer.Control = func(_, address string, _ syscall.RawConn) error {
			a, err := netip.ParseAddrPort(address)
			if err != nil || !public(a.Addr()) {
				return errPrivateAddress
			}
			return nil
		}
	}
	return &http.Client{
		Transport: transport,
		// A followed 302 turns the POST into a GET, whose 200 would report a message nobody got.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

func deliverHTTP(ctx context.Context, st *state, d Delivery, m request) error {
	target := m.URL
	if target == "" {
		if target = st.defaultURL(d.Channel); target == "" {
			return &Error{Kind: ErrNoRoute, Detail: "NOTIFICATIONS_" + strings.ToUpper(d.Channel) + "_URL is not set"}
		}
	}
	// The configuration or queued payload can have changed since Prepare.
	if err := checkURL(target, st.cfg.AllowInsecureURLs); err != nil {
		return invalid(err.Error())
	}
	for name, value := range m.Headers {
		if !validHeader(name, value) {
			return invalid("invalid header in the webhook message")
		}
	}
	ctx, cancel := context.WithTimeout(ctx, st.cfg.Timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(m.Body))
	if err != nil {
		return invalid("build the request")
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "origo-notifications")
	req.Header.Set("Idempotency-Key", d.ID)
	for name, value := range m.Headers {
		req.Header.Set(name, value)
	}
	resp, err := st.client.Do(req)
	if err != nil {
		if u, ok := errors.AsType[*url.Error](err); ok {
			err = u.Err // without the URL, which is the secret of a Slack webhook
		}
		if errors.Is(err, errPrivateAddress) {
			return invalid(errPrivateAddress.Error())
		}
		return &Error{Kind: ErrDelivery, Detail: "the request failed", Err: err}
	}
	defer func() { _ = resp.Body.Close() }()
	var body []byte
	// After a 101 the body is the open connection, which the timeout no longer ends: reading
	// it would hold the worker for as long as the receiver likes.
	if resp.StatusCode != http.StatusSwitchingProtocols {
		body, _ = io.ReadAll(io.LimitReader(resp.Body, maxResponseBody))
	}
	return checkResponse(d.Channel, resp, body, core.Now(ctx))
}

func checkResponse(channel string, resp *http.Response, body []byte, now time.Time) error {
	code := resp.StatusCode
	if code >= 200 && code < 300 {
		return nil
	}
	e := &Error{Kind: ErrDelivery, Detail: "the receiver answered " + strconv.Itoa(code)}
	if channel == ChannelSlack && len(body) > 0 {
		// Slack says why in a word, such as invalid_blocks.
		e.Detail += " " + strconv.Quote(string(body[:min(len(body), maxSlackReason)]))
	}
	switch {
	case code == http.StatusTooManyRequests:
		e.Err, e.RetryAfter = ErrRateLimited, retryAfter(resp.Header.Get("Retry-After"), now)
	case code == http.StatusRequestTimeout, code == http.StatusTooEarly,
		code == http.StatusConflict: // an earlier try with the same Idempotency-Key is still running
	case code < 500:
		e.Err = ErrRejected
	}
	return e
}

// retryAfter parses the header, in seconds or as a date relative to now, and returns 0
// without a usable one.
func retryAfter(header string, now time.Time) time.Duration {
	header = strings.TrimSpace(header)
	if n, err := strconv.ParseUint(header, 10, 64); err == nil {
		maxSecs := uint64(maxRetryAfter / time.Second)
		return time.Duration(min(n, maxSecs)) * time.Second
	} else if errors.Is(err, strconv.ErrRange) {
		return maxRetryAfter
	}
	if t, err := http.ParseTime(header); err == nil {
		return min(max(t.Sub(now), 0), maxRetryAfter)
	}
	return 0
}
