package safehttp

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func addrs(list ...string) []netip.Addr {
	out := make([]netip.Addr, len(list))
	for i, a := range list {
		out[i] = netip.MustParseAddr(a)
	}
	return out
}

func TestPublic(t *testing.T) {
	for a, want := range map[string]bool{
		"8.8.8.8": true, "1.1.1.1": true, "100.63.255.255": true, "100.128.0.0": true, "172.32.0.1": true,
		"2606:4700:4700::1111": true, "2a00:1450:4002:402::200e": true, "::ffff:8.8.8.8": true,

		"0.0.0.0": false, "0.1.2.3": false, "::": false,
		"127.0.0.1": false, "127.255.255.254": false, "::1": false,
		"10.0.0.1": false, "172.16.0.1": false, "172.31.255.255": false, "192.168.1.1": false, "fc00::1": false, "fd12::1": false,
		"169.254.169.254": false, "169.254.0.1": false, "fe80::1": false, "fe80::1%en0": false, "fec0::1": false,
		"fd00:ec2::254": false,
		"100.64.0.0":    false, "100.100.100.200": false, "100.127.255.255": false,
		"192.0.0.192": false, "192.0.2.1": false, "198.51.100.1": false, "203.0.113.1": false, "2001:db8::1": false, "3fff::1": false,
		"192.88.99.1": false, "198.18.0.1": false, "198.19.255.255": false, "240.0.0.1": false, "255.255.255.255": false,
		"224.0.0.1": false, "239.255.255.255": false, "ff02::1": false, "ff0e::1": false,
		"::ffff:127.0.0.1": false, "::ffff:10.0.0.1": false, "::ffff:169.254.169.254": false, "::ffff:100.64.0.1": false,
		"::127.0.0.1": false, "::8.8.8.8": false, "::ffff:0:127.0.0.1": false,
		"64:ff9b::a9fe:a9fe": false, "64:ff9b::808:808": false, "64:ff9b:1::1": false, "2002:7f00:1::": false, "2001::1": false,
		"100::1": false, "5f00::1": false,
	} {
		if got := Public(netip.MustParseAddr(a)); got != want {
			t.Errorf("Public(%s) = %v", a, got)
		}
	}
	if Public(netip.Addr{}) {
		t.Error("the zero address is public")
	}
}

func FuzzPublic(f *testing.F) {
	for _, a := range addrs("127.0.0.1", "8.8.8.8", "::ffff:10.0.0.1", "64:ff9b::1", "2606:4700::1", "169.254.169.254") {
		f.Add(a.AsSlice())
	}
	f.Fuzz(func(t *testing.T, raw []byte) {
		a, ok := netip.AddrFromSlice(raw)
		if !ok || !Public(a) {
			return
		}
		u := a.Unmap()
		if u.IsLoopback() || u.IsPrivate() || u.IsLinkLocalUnicast() || u.IsMulticast() || u.IsUnspecified() || !u.IsGlobalUnicast() {
			t.Fatalf("%v is public", a)
		}
		if a.Is4() && Public(netip.AddrFrom16(a.As16())) != Public(a) {
			t.Fatalf("%v and its IPv4-mapped form differ", a)
		}
	})
}

func TestCheck(t *testing.T) {
	names := map[string][]netip.Addr{
		"example.com": addrs("8.8.8.8", "2606:4700::1"), "inside.example.com": addrs("10.0.0.1"),
		"mixed.example.com": addrs("8.8.8.8", "127.0.0.1"), "empty.example.com": nil, "2130706433": addrs("127.0.0.1"),
	}
	lookup := func(_ context.Context, host string) ([]netip.Addr, error) {
		if a, ok := names[host]; ok {
			return a, nil
		}
		return nil, &net.DNSError{Err: "no such host", Name: host}
	}
	c, private := New(Options{Lookup: lookup}), New(Options{AllowPrivate: true, Lookup: lookup})
	for _, tt := range []struct {
		url           string
		want, private error
	}{
		{"https://example.com/hook?token=secret", nil, nil},
		{"https://example.com:8443", nil, nil},
		{"https://8.8.8.8/", nil, nil},
		{"https://[2606:4700::1]/", nil, nil},
		{"http://example.com/", ErrURL, nil},
		{"https://inside.example.com/", ErrAddress, nil},
		{"https://mixed.example.com/", ErrAddress, nil},
		{"https://127.0.0.1/", ErrAddress, nil},
		{"https://2130706433/", ErrAddress, nil},
		{"https://[::1]/", ErrAddress, nil},
		{"https://[::ffff:127.0.0.1]/", ErrAddress, nil},
		{"https://[fe80::1%25en0]/", ErrAddress, nil},
		{"https://169.254.169.254/latest/meta-data", ErrAddress, nil},
		{"https://unknown.example.com/", ErrLookup, nil},
		{"https://empty.example.com/", ErrLookup, nil},
		{"https://user:secret@example.com/", ErrURL, ErrURL},
		{"https:///hook", ErrURL, ErrURL},
		{"https:example.com", ErrURL, ErrURL},
		{"ftp://example.com/", ErrURL, ErrURL},
		{"file:///etc/passwd", ErrURL, ErrURL},
		{"example.com/hook", ErrURL, ErrURL},
		{"https://example.com/\x00", ErrURL, ErrURL},
		{"", ErrURL, ErrURL},
		{"https://example.com/" + strings.Repeat("a", maxURLBytes), ErrURL, ErrURL},
	} {
		if err := c.Check(t.Context(), tt.url); err != tt.want {
			t.Errorf("Check(%q) = %v, want %v", tt.url, err, tt.want)
		}
		if err := private.Check(t.Context(), tt.url); err != tt.private {
			t.Errorf("Check(%q) with AllowPrivate = %v, want %v", tt.url, err, tt.private)
		}
	}
}

func FuzzCheck(f *testing.F) {
	for _, u := range []string{"https://example.com/", "https://user@127.0.0.1", "http://[::1]:80/", "https://0x7f.1/"} {
		f.Add(u)
	}
	c := New(Options{Lookup: func(context.Context, string) ([]netip.Addr, error) { return addrs("8.8.8.8"), nil }})
	f.Fuzz(func(t *testing.T, raw string) {
		err := c.Check(t.Context(), raw)
		if err != nil {
			if err != ErrURL && err != ErrAddress && err != ErrLookup {
				t.Fatalf("Check = %v", err)
			}
			return
		}
		u, err := url.Parse(raw)
		if err != nil || u.Scheme != "https" || u.User != nil || u.Hostname() == "" {
			t.Fatalf("Check accepts %q", raw)
		}
		if a, err := netip.ParseAddr(u.Hostname()); err == nil && !Public(a) {
			t.Fatalf("Check accepts %q", raw)
		}
	})
}

// target serves TLS on loopback; client reaches it as example.com, on the public address
// that its resolver answers.
func target(t *testing.T, h http.HandlerFunc, lookup func(n int) []netip.Addr) (c *Client, dialed *[]string) {
	t.Helper()
	s := httptest.NewTLSServer(h)
	t.Cleanup(s.Close)
	n := 0
	c = New(Options{Lookup: func(context.Context, string) ([]netip.Addr, error) { n++; return lookup(n), nil }})
	t.Cleanup(c.Close)
	c.transport.TLSClientConfig = &tls.Config{RootCAs: s.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs}
	dialed = new([]string)
	c.dial = func(ctx context.Context, network, address string) (net.Conn, error) {
		*dialed = append(*dialed, address)
		return (&net.Dialer{}).DialContext(ctx, network, s.Listener.Addr().String())
	}
	return c, dialed
}

func post(t *testing.T, c *Client, u string) (int, error) {
	t.Helper()
	r, err := http.NewRequestWithContext(t.Context(), http.MethodPost, u, strings.NewReader("body"))
	if err != nil {
		t.Fatal(err)
	}
	resp, err := c.Do(r)
	if err != nil {
		return 0, err
	}
	_ = resp.Body.Close()
	return resp.StatusCode, nil
}

// A name that is public when it is checked and private a moment later never gets the
// request: the address that was checked is the one that is dialed.
func TestRebinding(t *testing.T) {
	answers := func(n int) []netip.Addr {
		if n == 1 {
			return addrs("8.8.8.8")
		}
		return addrs("127.0.0.1")
	}
	c, dialed := target(t, func(http.ResponseWriter, *http.Request) { t.Error("the request arrived") }, answers)
	if err := c.Check(t.Context(), "https://example.com/hook"); err != nil {
		t.Fatal(err)
	}
	if _, err := post(t, c, "https://example.com/hook"); !errors.Is(err, ErrAddress) || len(*dialed) != 0 {
		t.Errorf("Do = %v, dialed %v", err, *dialed)
	}

	c, dialed = target(t, func(http.ResponseWriter, *http.Request) {}, answers)
	if code, err := post(t, c, "https://example.com/hook"); code != 200 || err != nil {
		t.Errorf("Do = %d, %v", code, err)
	}
	if len(*dialed) != 1 || (*dialed)[0] != "8.8.8.8:443" {
		t.Errorf("dialed %v, want the checked address", *dialed)
	}
}

func TestDoFollowsNoRedirectAndNoProxy(t *testing.T) {
	proxy := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("the proxy got the request") }))
	defer proxy.Close()
	t.Setenv("HTTPS_PROXY", proxy.URL)
	requests := 0
	c, _ := target(t, func(w http.ResponseWriter, r *http.Request) {
		requests++
		http.Redirect(w, r, "https://127.0.0.1/", http.StatusTemporaryRedirect)
	}, func(int) []netip.Addr { return addrs("8.8.8.8") })
	if code, err := post(t, c, "https://example.com/"); code != 307 || err != nil || requests != 1 {
		t.Errorf("Do = %d, %v after %d requests", code, err, requests)
	}
}

func TestErrorsHideTheURL(t *testing.T) {
	c, _ := target(t, nil, func(int) []netip.Addr { return addrs("8.8.8.8") })
	c.dial = func(context.Context, string, string) (net.Conn, error) { return nil, errors.New("refused") }
	for _, u := range []string{"https://example.com/secret", "http://example.com/secret", "https://user:secret@example.com/"} {
		if _, err := post(t, c, u); err == nil || strings.Contains(err.Error(), "secret") {
			t.Errorf("Do(%s) = %v", u, err)
		}
	}
}

func TestAllowPrivate(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(204) }))
	defer s.Close()
	c := New(Options{AllowPrivate: true})
	defer c.Close()
	if code, err := post(t, c, s.URL); code != 204 || err != nil {
		t.Errorf("Do = %d, %v", code, err)
	}
}

func TestDialSharesTheTime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New(Options{Lookup: func(context.Context, string) ([]netip.Addr, error) {
			return addrs("2606:4700::1", "1.1.1.1", "8.8.8.8"), nil
		}})
		var tried []string
		answers := ""
		c.dial = func(ctx context.Context, _, address string) (net.Conn, error) {
			if tried = append(tried, address); address == answers {
				conn, _ := net.Pipe()
				return conn, nil
			}
			<-ctx.Done()
			return nil, ctx.Err()
		}
		start := time.Now()
		if _, err := c.dialContext(t.Context(), "tcp", "example.com:443"); !errors.Is(err, context.DeadlineExceeded) || time.Since(start) != dialTimeout || len(tried) != 3 {
			t.Errorf("dial = %v after %v, tried %v", err, time.Since(start), tried)
		}
		start, answers = time.Now(), "8.8.8.8:443"
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		defer cancel()
		conn, err := c.dialContext(ctx, "tcp", "example.com:443")
		if err != nil || time.Since(start) != 2*time.Second {
			t.Fatalf("dial = %v after %v", err, time.Since(start))
		}
		_ = conn.Close()
	})
}
