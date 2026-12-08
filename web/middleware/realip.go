package middleware

import (
	"net"
	"net/http"
	"net/netip"
	"strings"
)

// RealIP returns fail-closed middleware that rewrites r.RemoteAddr to the client IP
// resolved from X-Forwarded-For or X-Real-IP when the immediate peer IP belongs to
// trustedProxies.
//
// If trustedProxies contains no valid prefixes, RealIP returns a no-op middleware
// and leaves r.RemoteAddr untouched. When trusted, X-Forwarded-For is walked from
// right to left, skipping trusted proxy hops and stopping fail-closed if any hop is
// malformed. When resolved, r.RemoteAddr is set to the client IP address without a port.
func RealIP(trustedProxies ...netip.Prefix) func(http.Handler) http.Handler {
	var trusted []netip.Prefix
	for _, p := range trustedProxies {
		if !p.IsValid() {
			continue
		}
		if p.Addr().Is4In6() && p.Bits() >= 96 {
			p = netip.PrefixFrom(p.Addr().Unmap(), p.Bits()-96)
		}
		trusted = append(trusted, p.Masked())
	}
	if len(trusted) == 0 {
		return func(next http.Handler) http.Handler { return next }
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			peer, ok := parsePeerIP(r.RemoteAddr)
			if !ok || !isTrusted(peer, trusted) {
				next.ServeHTTP(w, r)
				return
			}
			if client, ok := forwardedClientIP(r, trusted); ok {
				r.RemoteAddr = client.String()
			}
			next.ServeHTTP(w, r)
		})
	}
}

func parsePeerIP(remoteAddr string) (netip.Addr, bool) {
	host, _, err := net.SplitHostPort(remoteAddr)
	if err != nil {
		host = remoteAddr
	}
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return netip.Addr{}, false
	}
	return addr.Unmap(), true
}

func isTrusted(addr netip.Addr, trusted []netip.Prefix) bool {
	for _, p := range trusted {
		if p.Contains(addr) {
			return true
		}
	}
	return false
}

func forwardedClientIP(r *http.Request, trusted []netip.Prefix) (netip.Addr, bool) {
	if xff := r.Header.Values("X-Forwarded-For"); len(xff) > 0 {
		var (
			hasAny    bool
			lastValid netip.Addr
		)
		for i := len(xff) - 1; i >= 0; i-- {
			line := xff[i]
			for line != "" {
				var token string
				if idx := strings.LastIndexByte(line, ','); idx >= 0 {
					token = strings.TrimSpace(line[idx+1:])
					line = line[:idx]
				} else {
					token = strings.TrimSpace(line)
					line = ""
				}
				if token == "" {
					continue
				}
				hasAny = true
				addr, err := netip.ParseAddr(token)
				if err != nil {
					// Fail closed on malformed entries rather than trusting unverified hops to the left.
					return netip.Addr{}, false
				}
				addr = addr.Unmap()
				if !isTrusted(addr, trusted) {
					return addr, true
				}
				lastValid = addr
			}
		}
		if hasAny {
			return lastValid, true
		}
	}
	if xri := r.Header.Values("X-Real-IP"); len(xri) > 0 {
		token := strings.TrimSpace(xri[len(xri)-1])
		if token != "" {
			if addr, err := netip.ParseAddr(token); err == nil {
				return addr.Unmap(), true
			}
		}
	}
	return netip.Addr{}, false
}
