package core

import (
	"context"
	"net/netip"

	"github.com/go-origo/origo/internal/channel"
)

// ClientAddr returns the IP address of the client that made the call: the peer of
// the HTTP request, WebSocket handshake, MCP over HTTP request or gRPC call. A
// command called by another one has the address of the first.
//
// It is the zero Addr, for which IsValid is false, where no client is known: CLI,
// MCP over stdio, cron, queue, a direct Call, a Unix socket.
//
// Behind a reverse proxy the peer is the proxy. On HTTP, WebSocket and MCP, put
// middleware.RealIP with the proxy's addresses in web.Config.Middleware to get the
// client; headers such as X-Forwarded-For are never trusted without it. A gRPC
// call always has its peer's address.
//
// To count calls by client use ClientNetwork instead.
func ClientAddr(ctx context.Context) netip.Addr {
	if ctx == nil {
		return netip.Addr{}
	}
	remote, _ := ctx.Value(channel.RemoteAddrKey{}).(string)
	return channel.ParseRemoteAddr(remote)
}

// ClientNetwork returns the addresses the client of ClientAddr can use at will: one
// IPv4 address, or a whole IPv6 /64. It is the key for limits, since a limit by
// single IPv6 address is avoided by changing address:
//
//	a.With(cache.Throttle("search",
//		func(ctx context.Context, _ core.NoInput) string { return core.ClientNetwork(ctx).String() },
//		cache.Limit{Max: 10, Per: time.Second}))
//
// It is the zero Prefix where no client is known, so those calls share one count.
func ClientNetwork(ctx context.Context) netip.Prefix {
	return channel.ClientNetwork(ClientAddr(ctx))
}
