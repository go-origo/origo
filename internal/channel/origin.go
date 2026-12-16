package channel

import (
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strings"
)

// BrowserRequestAllowed checks the request authority before considering its Origin.
//
// An Origin is allowed when its host and port are those of the request, or when
// origins lists it. Loopback gets no exception: any local server or dev tool can
// serve a page on another port, and browsers send it the cookies of localhost.
// The scheme is not compared, since a proxy may end TLS before the request gets
// here, except that a TLS request refuses a plain http page.
func BrowserRequestAllowed(r *http.Request, hosts, origins []string) bool {
	authority, err := url.Parse("http://" + r.Host)
	if err != nil || authority.Host == "" || authority.Host != r.Host {
		return false
	}
	local := loopbackHost(authority.Hostname())
	if !local && !slices.ContainsFunc(hosts, func(host string) bool { return strings.EqualFold(host, r.Host) }) {
		return false
	}
	values := r.Header.Values("Origin")
	if len(values) == 0 {
		return true
	}
	if len(values) != 1 {
		return false
	}
	origin := values[0]
	u, err := url.Parse(origin)
	if err != nil || u.Host == "" || u.User != nil || u.ForceQuery || u.RawQuery != "" || strings.Contains(origin, "#") ||
		(u.Path != "" && u.Path != "/") || (u.Scheme != "http" && u.Scheme != "https") {
		return false
	}
	return strings.EqualFold(u.Host, r.Host) && (r.TLS == nil || u.Scheme == "https") ||
		slices.ContainsFunc(origins, func(allowed string) bool {
			return strings.EqualFold(strings.TrimSuffix(allowed, "/"), strings.TrimSuffix(origin, "/"))
		})
}

func loopbackHost(host string) bool {
	ip, err := netip.ParseAddr(host)
	return strings.EqualFold(host, "localhost") || err == nil && ip.IsLoopback()
}
