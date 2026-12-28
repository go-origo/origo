// Package safehttp sends HTTP requests to URLs that users of an app choose, such as the
// endpoints of origo/webhook, without letting them reach the network the app runs in
// (server-side request forgery).
//
// A Client accepts https URLs whose host has only public addresses. It resolves the name
// once and connects to an address it checked, so that a second DNS answer can't replace it
// (DNS rebinding). It follows no redirect, ignores the proxy variables of the environment,
// since a proxy would resolve the name itself. Its errors are fixed texts, fit for the user:
// the URL may hold a secret, and the addresses of a connection describe the app's network.
package safehttp

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode"
)

var (
	// ErrURL is the error for a URL that no request may go to, whatever its host resolves to.
	ErrURL = errors.New("it must be an https URL without a user name or password, such as https://example.com/hook")
	// ErrPort is the error for a port that does not exist.
	ErrPort = errors.New("the port must be between 1 and 65535")
	// ErrName is the error for a host name with other characters than ASCII, which only some
	// resolvers accept.
	ErrName = errors.New("write the host name in its ASCII form, such as xn--bcher-kva.example")
	// ErrAddress is the error for a host with an address that is not public.
	ErrAddress = errors.New("the host is not on a public address")
	// ErrLookup is the error for a host name without an address. Another attempt may find one.
	ErrLookup = errors.New("the host name can't be resolved")

	errProtocol    = errors.New("the server switched protocols")
	errRefused     = errors.New("the connection was refused")
	errReset       = errors.New("the connection was closed without an answer")
	errUnreachable = errors.New("the host can't be reached")
	errTimeout     = errors.New("the connection timed out")
	errCertificate = errors.New("the TLS certificate is not valid")
	errFailed      = errors.New("the request failed")
)

const (
	lookupTimeout  = 5 * time.Second
	dialTimeout    = 10 * time.Second
	maxURLBytes    = 2048
	maxHeaderBytes = 64 << 10
)

// Options configure a Client.
type Options struct {
	// AllowPrivate allows http, and any address, for local development and tests.
	AllowPrivate bool
	// Lookup replaces the resolver, in tests.
	Lookup func(ctx context.Context, host string) ([]netip.Addr, error)
}

// Client sends requests to public addresses. Create it with New.
type Client struct {
	private   bool
	lookup    func(ctx context.Context, host string) ([]netip.Addr, error)
	dial      func(ctx context.Context, network, address string) (net.Conn, error)
	transport *http.Transport
}

// New returns a Client.
func New(o Options) *Client {
	c := &Client{private: o.AllowPrivate, lookup: o.Lookup, dial: (&net.Dialer{Timeout: dialTimeout}).DialContext}
	if c.lookup == nil {
		c.lookup = func(ctx context.Context, host string) ([]netip.Addr, error) {
			return net.DefaultResolver.LookupNetIP(ctx, "ip", host)
		}
	}
	c.transport = &http.Transport{
		DialContext:            c.dialContext,
		ForceAttemptHTTP2:      true,
		TLSHandshakeTimeout:    dialTimeout,
		IdleConnTimeout:        90 * time.Second,
		MaxIdleConns:           100,
		MaxResponseHeaderBytes: maxHeaderBytes,
	}
	return c
}

// Check reports whether a request to rawURL may be sent now, resolving its host: ErrURL,
// ErrPort, ErrName, ErrAddress or ErrLookup if not. Do checks again, since a name can change. With
// AllowPrivate it does not resolve the host.
func (c *Client) Check(ctx context.Context, rawURL string) error {
	if len(rawURL) > maxURLBytes {
		return ErrURL
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return ErrURL
	}
	if err := c.checkURL(u); err != nil || c.private {
		return err
	}
	_, err = c.addresses(ctx, u.Hostname())
	return err
}

func (c *Client) checkURL(u *url.URL) error {
	if u.Scheme != "https" && (u.Scheme != "http" || !c.private) || u.Hostname() == "" || u.User != nil {
		return ErrURL
	}
	if port := u.Port(); port != "" {
		if n, err := strconv.ParseUint(port, 10, 16); err != nil || n == 0 {
			return ErrPort
		}
	}
	if strings.ContainsFunc(u.Hostname(), func(r rune) bool { return r > unicode.MaxASCII }) {
		return ErrName
	}
	return nil
}

// Do sends r once and returns the answer, also a redirect. The context of r limits it, the
// reading of the body included, and its error is returned as it is.
func (c *Client) Do(r *http.Request) (*http.Response, error) {
	if err := c.checkURL(r.URL); err != nil {
		return nil, err
	}
	resp, err := c.transport.RoundTrip(r)
	if err != nil {
		if ctxErr := r.Context().Err(); ctxErr != nil {
			return nil, ctxErr
		}
		return nil, reason(err)
	}
	if resp.StatusCode == http.StatusSwitchingProtocols {
		// The transport gives the connection away, even when r asked for no upgrade: the
		// context would no longer end it.
		_ = resp.Body.Close()
		return nil, errProtocol
	}
	return resp, nil
}

// reason returns the fixed text for an error of the transport.
func reason(err error) error {
	for _, e := range []error{ErrURL, ErrAddress, ErrLookup} {
		if errors.Is(err, e) {
			return e
		}
	}
	if _, ok := errors.AsType[*tls.CertificateVerificationError](err); ok {
		return errCertificate
	}
	if e, ok := errors.AsType[net.Error](err); ok && e.Timeout() {
		return errTimeout
	}
	switch {
	case errors.Is(err, syscall.ECONNREFUSED):
		return errRefused
	case errors.Is(err, syscall.ECONNRESET), errors.Is(err, syscall.EPIPE), errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
		return errReset
	case errors.Is(err, syscall.EHOSTUNREACH), errors.Is(err, syscall.ENETUNREACH):
		return errUnreachable
	}
	return errFailed
}

// Close closes the idle connections.
func (c *Client) Close() { c.transport.CloseIdleConnections() }

// addresses resolves host and refuses it when any of its addresses is not public: one that
// mixes them is an attempt to get past the check.
func (c *Client) addresses(ctx context.Context, host string) ([]netip.Addr, error) {
	addrs := make([]netip.Addr, 0, 4)
	if a, err := netip.ParseAddr(host); err == nil {
		addrs = append(addrs, a)
	} else {
		ctx, cancel := context.WithTimeout(ctx, lookupTimeout)
		defer cancel()
		if addrs, err = c.lookup(ctx, host); err != nil || len(addrs) == 0 {
			return nil, ErrLookup
		}
	}
	for _, a := range addrs {
		if !c.private && !Public(a) {
			return nil, ErrAddress
		}
	}
	return addrs, nil
}

// dialContext connects to the first address of the host that answers. Each gets an equal
// part of the time left, so that one that never answers leaves time for the next.
func (c *Client) dialContext(ctx context.Context, network, address string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, ErrURL
	}
	addrs, err := c.addresses(ctx, host)
	if err != nil {
		return nil, err
	}
	end := time.Now().Add(dialTimeout)
	if d, ok := ctx.Deadline(); ok && d.Before(end) {
		end = d
	}
	var first error
	for i, a := range addrs {
		one, cancel := context.WithTimeout(ctx, time.Until(end)/time.Duration(len(addrs)-i))
		conn, err := c.dial(one, network, net.JoinHostPort(a.String(), port))
		cancel()
		if err == nil {
			return conn, nil
		}
		if first == nil {
			first = err
		}
	}
	return nil, first
}

// special are the IPv4 prefixes of the IANA special-purpose registry that netip.Addr has no
// method for, and those inside 2000::/3, the IPv6 space for the public internet.
var special = prefixes(
	"0.0.0.0/8",       // this network
	"100.64.0.0/10",   // carrier-grade NAT, and the metadata address of some clouds
	"192.0.0.0/24",    // protocol assignments
	"192.0.2.0/24",    // documentation
	"192.88.99.0/24",  // 6to4 relays
	"198.18.0.0/15",   // benchmarks
	"198.51.100.0/24", // documentation
	"203.0.113.0/24",  // documentation
	"240.0.0.0/4",     // reserved, and broadcast
	"2001::/23",       // protocol assignments, such as Teredo, which holds an IPv4 address
	"2001:db8::/32",   // documentation
	"2002::/16",       // 6to4, which holds an IPv4 address
	"3fff::/20",       // documentation
)

var global = netip.MustParsePrefix("2000::/3")

func prefixes(list ...string) []netip.Prefix {
	out := make([]netip.Prefix, len(list))
	for i, p := range list {
		out[i] = netip.MustParsePrefix(p)
	}
	return out
}

// Public reports whether a is an address of the public internet: not loopback, private,
// link-local (as 169.254.169.254, the metadata of clouds), shared, multicast, unspecified,
// documentation or reserved. An IPv4-mapped IPv6 address counts as the IPv4 address it
// holds, and one that translates or tunnels to IPv4, such as NAT64, is never public.
func Public(a netip.Addr) bool {
	a = a.Unmap().WithZone("")
	if !a.IsGlobalUnicast() || a.IsPrivate() || a.Is6() && !global.Contains(a) {
		return false
	}
	for _, p := range special {
		if p.Contains(a) {
			return false
		}
	}
	return true
}
