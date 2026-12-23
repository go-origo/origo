package channel

import "net/netip"

// RemoteAddrKey carries the peer address of a request as a string, in the form of
// http.Request.RemoteAddr. The web channel uses Request.RemoteAddr instead, which
// saves an allocation per request; core reads both.
type RemoteAddrKey struct{}

// ParseRemoteAddr returns the IP of an http.Request.RemoteAddr, with or without a
// port (middleware.RealIP sets none), or the zero Addr if it holds none. An IPv4
// address mapped to IPv6 is returned as IPv4, and a zone is dropped.
func ParseRemoteAddr(s string) netip.Addr {
	if ap, err := netip.ParseAddrPort(s); err == nil {
		return ap.Addr().Unmap().WithZone("")
	}
	addr, _ := netip.ParseAddr(s)
	return addr.Unmap().WithZone("")
}

// ClientNetwork groups the addresses one client can use at will: an IPv4 address,
// or a whole IPv6 /64.
func ClientNetwork(addr netip.Addr) netip.Prefix {
	bits := addr.BitLen()
	if addr.Is6() {
		bits = 64
	}
	p, _ := addr.Prefix(bits)
	return p
}
