package httpclient

import (
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"
)

// resolve returns the URL of a request: rawURL against the base URL, with its placeholders
// filled and the query parameters of the client added.
func (s *settings) resolve(rawURL string) (*url.URL, error) {
	joined := rawURL
	if s.baseURL != "" && !strings.HasPrefix(rawURL, "http://") && !strings.HasPrefix(rawURL, "https://") {
		base, baseQuery, _ := strings.Cut(s.baseURL, "?")
		path, query, _ := strings.Cut(rawURL, "?")
		joined = strings.TrimRight(base, "/") + "/" + strings.TrimLeft(path, "/")
		if query := strings.Trim(baseQuery+"&"+query, "&"); query != "" {
			joined += "?" + query
		}
	}
	expanded, err := expand(joined, s.params)
	if err != nil {
		return nil, err
	}
	u, err := url.Parse(expanded)
	switch {
	case err != nil:
		return nil, fmt.Errorf("httpclient: the URL is not valid: %s", reason(withoutURL(err)))
	case u.Scheme == "" && s.baseURL == "":
		return nil, fmt.Errorf("httpclient: the URL %s is not absolute, and the client has no BaseURL", s.display(u))
	case u.Scheme != "http" && u.Scheme != "https":
		return nil, fmt.Errorf("httpclient: the URL %s must start with http:// or https://", s.display(u))
	case u.Host == "":
		return nil, fmt.Errorf("httpclient: the URL %s has no host", s.display(u))
	}
	if len(s.query) > 0 {
		u.RawQuery = strings.Trim(u.RawQuery+"&"+s.query.Encode(), "&")
	}
	return u, nil
}

var placeholders = regexp.MustCompile(`\{\+?[A-Za-z_][A-Za-z0-9_]*\}`)

// expand fills the {name} and {+name} placeholders of rawURL.
func expand(rawURL string, params map[string]string) (string, error) {
	if params == nil {
		// Without parameters only a name in braces is a placeholder, so that a query string may
		// hold JSON.
		if missing := placeholders.FindString(rawURL); missing != "" {
			return "", fmt.Errorf("httpclient: the URL has a %s placeholder without a value: give it one with URLParameters", missing)
		}
		return rawURL, nil
	}
	var expanded strings.Builder
	rest := rawURL
	for {
		prefix, tail, _ := strings.Cut(rest, "{")
		placeholder, suffix, ok := strings.Cut(tail, "}")
		if !ok {
			break
		}
		expanded.WriteString(prefix)
		rest = suffix
		name, raw := strings.CutPrefix(placeholder, "+")
		value, ok := params[name]
		switch {
		case !ok:
			return "", fmt.Errorf("httpclient: the URL has a {%s} placeholder without a value: give it one with URLParameters", placeholder)
		case raw:
			expanded.WriteString(escape(value, isReserved))
		case value == "" || value == "." || value == "..":
			// Servers resolve . and .., even encoded, and an empty segment changes the path.
			return "", fmt.Errorf("httpclient: the URL parameter %s can't be %q", name, value)
		default:
			expanded.WriteString(escape(value, isUnreserved))
		}
	}
	expanded.WriteString(rest)
	return expanded.String(), nil
}

// escape percent-encodes each byte of s that keep does not keep.
func escape(s string, keep func(byte) bool) string {
	const hex = "0123456789ABCDEF"
	var escaped strings.Builder
	for i := range len(s) {
		if b := s[i]; keep(b) {
			escaped.WriteByte(b)
		} else {
			escaped.Write([]byte{'%', hex[b>>4], hex[b&15]})
		}
	}
	return escaped.String()
}

// isUnreserved reports whether a path segment may hold b as it is.
func isUnreserved(b byte) bool {
	return 'a' <= b && b <= 'z' || 'A' <= b && b <= 'Z' || '0' <= b && b <= '9' || strings.IndexByte("-._~", b) >= 0
}

// isReserved reports whether a URL may hold b as it is.
func isReserved(b byte) bool {
	return b > ' ' && b < 0x7f && strings.IndexByte("\"<>\\^`{|}", b) < 0
}

func (s *settings) display(u *url.URL) string { return displayURL(u, s.redactURL) }

// displayURL returns u for errors and logs: its scheme, host and, unless redacted, path.
func displayURL(u *url.URL, redacted bool) string {
	if u == nil { // a Response that a test made by hand
		return "(no URL)"
	}
	shown := url.URL{Scheme: u.Scheme, Host: u.Host}
	if !redacted {
		shown.Path, shown.RawPath = u.Path, u.RawPath
	}
	return shown.String()
}

// withoutURL returns the error that a [*url.Error] wraps, without the URL it repeats.
func withoutURL(err error) error {
	if urlErr, ok := errors.AsType[*url.Error](err); ok {
		return urlErr.Err
	}
	return err
}

// reason returns the text of err up to its first quoted part: net/http and net/url quote
// what they could not read, such as a Location header with a token in its query string.
func reason(err error) string {
	text, _, _ := strings.Cut(err.Error(), `"`)
	return strings.TrimRight(text, " :(")
}
