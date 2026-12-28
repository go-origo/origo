package core

import (
	"context"
	"strings"

	"github.com/go-origo/origo/internal/channel"
)

type (
	responseHeaderKey     struct{}
	responseHeaderSinkKey struct{}
)

// SetResponseHeader sets a response header on the current invocation when supported by the channel.
func SetResponseHeader(ctx context.Context, name, value string) {
	writeResponseHeader(ctx, name, value, false)
}

// AddResponseHeader appends a response header value on the current invocation when supported by the channel.
func AddResponseHeader(ctx context.Context, name, value string) {
	writeResponseHeader(ctx, name, value, true)
}

// WithoutResponseHeaders returns a ctx of the same invocation that sets no response headers,
// for a step whose headers would tell the client what it must not know.
func WithoutResponseHeaders(_ channel.Key, ctx context.Context) context.Context {
	outer, _ := ctx.Value(runCtxKey{}).(*runCtx)
	if outer == nil {
		return ctx
	}
	rc := &runCtx{Context: ctx, running: outer.running}
	rc.hdrs.Store(&headersDisabled)
	return rc
}

func writeResponseHeader(ctx context.Context, name, value string, add bool) {
	if ctx == nil || !validHeaderName(name) || !validHeaderValue(value) {
		return
	}
	rc, ok := ctx.(*runCtx)
	if !ok {
		rc, _ = ctx.Value(runCtxKey{}).(*runCtx)
	}
	if rc != nil {
		rc.writeHeader(name, value, add)
		return
	}
	if sink, _ := ctx.Value(responseHeaderSinkKey{}).(channel.ResponseHeaderSink); sink != nil {
		sink.WriteResponseHeader(name, value, add)
		return
	}
	sink, _ := ctx.Value(responseHeaderKey{}).(func(name, value string, add bool))
	if sink != nil {
		sink(name, value, add)
	}
}

func validHeaderName(name string) bool {
	if name == "" || strings.ContainsAny(name, "\r\n") {
		return false
	}
	for i := range len(name) {
		if !isTokenByte(name[i]) {
			return false
		}
	}
	return true
}

func validHeaderValue(value string) bool {
	if strings.ContainsAny(value, "\r\n") {
		return false
	}
	for i := range len(value) {
		b := value[i]
		if (b < ' ' && b != '\t') || b == 0x7f {
			return false
		}
		if b >= 0x80 {
			for _, r := range value[i:] {
				if (r < ' ' && r != '\t') || r == 0x7f || r == '\u0085' || r == '\u2028' || r == '\u2029' {
					return false
				}
			}
			return true
		}
	}
	return true
}

func isTokenByte(b byte) bool {
	if b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b >= '0' && b <= '9' {
		return true
	}
	switch b {
	case '!', '#', '$', '%', '&', '\'', '*', '+', '-', '.', '^', '_', '`', '|', '~':
		return true
	default:
		return false
	}
}
