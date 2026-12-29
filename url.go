package origo

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"
	"unicode"

	"github.com/go-origo/origo/web"
)

// URL returns the public address of path in this app, for a link that leaves it, such
// as the callback of a login provider:
//
//	link, err := origo.URL(ctx, "/auth/github/callback")
//	// https://api.example.com/auth/github/callback
//
// The address is APP_URL and never the Host header of the request, which the client
// chooses. path may have a query and a fragment, which are kept, and percent-encoding such
// as %2F; other characters that a URL cannot hold are escaped. No path changes the host:
// "//example.com" becomes APP_URL/example.com. A value from input goes through
// url.PathEscape or url.QueryEscape first, or its "/", "?" and "#" lead to another page.
//
// It fails when ctx comes from outside an invocation, such as context.Background, and
// for a path with a control character.
func URL(ctx context.Context, path string) (string, error) {
	app, err := appOf(ctx, "URL")
	if err != nil {
		return "", err
	}
	return joinURL(app.URL, path)
}

// FrontendURL is URL for a page of the frontend, under APP_FRONTEND_URL:
//
//	link, err := origo.FrontendURL(ctx, "/invoices/"+url.PathEscape(in.ID))
//	// https://app.example.com/invoices/42
func FrontendURL(ctx context.Context, path string) (string, error) {
	app, err := appOf(ctx, "FrontendURL")
	if err != nil {
		return "", err
	}
	return joinURL(app.FrontendURL, path)
}

// joinURL appends path to base, which publicURL returned. Its error never quotes path,
// whose query can hold a token.
func joinURL(base, path string) (string, error) {
	var b strings.Builder
	b.WriteString(base)
	if rest := strings.TrimLeft(path, "/"); rest != path || path != "" && path[0] != '?' && path[0] != '#' {
		b.WriteByte('/')
		path = rest
	}
	for i := range len(path) {
		switch c := path[i]; {
		case c < ' ' || c == 0x7f:
			return "", errors.New("origo: the path of a URL has a control character")
		case c > 0x7f || strings.IndexByte(" \"<>\\^`{|}", c) >= 0,
			c == '%' && (len(path) < i+3 || !isHex(path[i+1]) || !isHex(path[i+2])):
			fmt.Fprintf(&b, "%%%02X", c)
		default:
			b.WriteByte(c)
		}
	}
	return b.String(), nil
}

func isHex(c byte) bool {
	return c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F'
}

// resolveURLs fills App.URL and App.FrontendURL with their defaults, and checks them.
func resolveURLs(cfg *Config, env *Env) error {
	app := &cfg.AppConfig
	var err, frontendErr error
	app.URL, err = publicURL(env.key("APP_URL"), cmp.Or(app.URL, localURL(cfg.http)))
	if app.FrontendURL == "" {
		app.FrontendURL = app.URL
	} else {
		app.FrontendURL, frontendErr = publicURL(env.key("APP_FRONTEND_URL"), app.FrontendURL)
	}
	return errors.Join(err, frontendErr)
}

// publicURL returns value without a trailing slash. Its errors never quote value,
// which can hold a password.
func publicURL(name, value string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(value))
	switch {
	case err != nil || u.Scheme != "http" && u.Scheme != "https" || u.Hostname() == "":
		return value, fmt.Errorf("origo: %s must be an absolute http or https URL, such as https://api.example.com", name)
	case u.User != nil:
		return value, fmt.Errorf("origo: %s must not have a user name or a password", name)
	case strings.ContainsAny(value, "?#"):
		return value, fmt.Errorf("origo: %s must not have a query or a fragment", name)
	case strings.ContainsFunc(u.Hostname(), func(r rune) bool { return r > unicode.MaxASCII }):
		return value, fmt.Errorf("origo: %s must have its host in ASCII: write an international name in its xn-- form", name)
	}
	return strings.TrimRight(u.String(), "/"), nil
}

// localURL is where a browser on this machine reaches the HTTP channel.
func localURL(h *web.Config) string {
	addr := "127.0.0.1:8080"
	if h != nil {
		addr = cmp.Or(h.Addr, addr)
	}
	// Addr may name a service, such as ":http".
	_, service, _ := net.SplitHostPort(addr)
	port, err := net.DefaultResolver.LookupPort(context.Background(), "tcp", service)
	if err != nil || port == 0 || port == 80 {
		return "http://localhost"
	}
	return "http://localhost:" + strconv.Itoa(port)
}

// deployURL says what keeps value from being a public address, or "".
func deployURL(value string) string {
	u, err := url.Parse(value)
	if err != nil || u.Host == "" {
		return "" // resolveURLs reports it
	}
	switch host := u.Hostname(); {
	case host == "localhost" || net.ParseIP(host).IsLoopback():
		return "is not set, or is localhost: links in mails and redirects would not work outside this machine"
	case u.Scheme != "https":
		return "is not https: links in mails and redirects would send users over an unencrypted connection"
	}
	return ""
}
