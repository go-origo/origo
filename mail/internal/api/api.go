// Package api is what the drivers of the mail module that post JSON to a provider's HTTP
// API share.
package api

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/go-origo/origo/mail"
)

const (
	maxErrorBody = 64 << 10
	maxDetail    = 300
)

// Client posts to one endpoint of a provider.
type Client struct {
	driver   string
	provider string
	http     http.Client
	endpoint string
}

// New returns a client that posts to path of baseURL with c, or with a default client if c
// is nil. Its errors begin with driver, such as "resend", and call the provider provider,
// such as "Resend".
func New(driver, provider string, c *http.Client, baseURL, path string) (*Client, error) {
	client := &Client{driver: driver, provider: provider}
	if c != nil {
		client.http = *c
	}
	if client.http.CheckRedirect == nil {
		// A followed 302 turns the POST into a GET, whose 200 would report
		// an email nobody accepted; a 307 would forward the message.
		client.http.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	}
	u, err := url.Parse(baseURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, errors.New(driver + ": invalid base URL: use http://host[:port][/path] or https://host[:port][/path]")
	}
	client.endpoint = strings.TrimSuffix(u.String(), "/") + path
	return client, nil
}

// Response is an answer of the provider other than a 2xx.
type Response struct {
	Status int
	Header http.Header
	// Body is the start of the body, at most 64 KiB.
	Body []byte
}

// Post sends payload as JSON. It returns nil, nil when the provider accepted it, and an
// error only when there was no answer.
func (c *Client) Post(ctx context.Context, header http.Header, payload any) (*Response, error) {
	// Resend refuses a reused idempotency key with a different body, so the same
	// payload must encode to the same bytes.
	body, err := json.Marshal(payload, json.Deterministic(true))
	if err != nil {
		return nil, c.fail("encode", "encode "+c.provider+" request", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, c.fail("send", "build "+c.provider+" request", err)
	}
	req.Header = header
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "origo-mail-"+c.driver)
	resp, err := c.http.Do(req)
	if err != nil {
		// The *url.Error names only the endpoint; the key travels in a header.
		return nil, c.fail("send", c.provider+" API request failed", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxErrorBody))
		return nil, nil
	}
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBody))
	return &Response{Status: resp.StatusCode, Header: resp.Header, Body: raw}, nil
}

func (c *Client) fail(op, detail string, err error) error {
	return &mail.Error{Kind: mail.ErrDelivery, Mailer: c.driver, Op: op, Detail: detail, Err: err}
}

// Unsupported reports a message that the mail module accepts but the provider of driver
// would refuse. It matches mail.ErrRejected, not mail.ErrInvalidMessage, so a failover
// mailer still tries the next mailer, which may deliver it.
func Unsupported(driver, detail string) error {
	return &mail.Error{Kind: mail.ErrDelivery, Mailer: driver, Op: "send", Detail: detail, Err: mail.ErrRejected}
}

// CheckKey fails for a key that cannot travel in a header, without quoting it. The error
// calls it name, such as "API key".
func CheckKey(driver, name, key string) error {
	if key == "" {
		return errors.New(driver + ": " + name + " is empty")
	}
	for i := range len(key) {
		if c := key[i]; c <= ' ' || c == 0x7f {
			return errors.New(driver + ": " + name + " contains spaces or control characters")
		}
	}
	return nil
}

// Clean returns the text s of a provider without key and control characters, cut to 300
// bytes.
func Clean(s, key string) string {
	s = strings.ReplaceAll(s, key, "[redacted]")
	s = strings.Map(func(r rune) rune {
		if r < ' ' || r == 0x7f {
			return ' '
		}
		return r
	}, s)
	s = strings.TrimSpace(s)
	if len(s) > maxDetail {
		s = strings.ToValidUTF8(s[:maxDetail], "") + "..."
	}
	return s
}

// Address formats a with its display name in UTF-8: providers parse the JSON string
// themselves, so RFC 2047 encoding would show up verbatim.
func Address(a mail.Address) string {
	if a.Name == "" {
		return a.Email
	}
	if strings.ContainsAny(a.Name, `()<>[]:;@\,."`) {
		r := strings.NewReplacer(`\`, `\\`, `"`, `\"`)
		return `"` + r.Replace(a.Name) + `" <` + a.Email + ">"
	}
	return a.Name + " <" + a.Email + ">"
}

// Addresses formats each of addrs with Address.
func Addresses(addrs []mail.Address) []string {
	if len(addrs) == 0 {
		return nil
	}
	out := make([]string, len(addrs))
	for i, a := range addrs {
		out[i] = Address(a)
	}
	return out
}
