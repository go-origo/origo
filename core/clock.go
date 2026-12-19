package core

import (
	"context"
	"time"

	"github.com/go-origo/origo/internal/channel"
)

// Now returns the current time of the app ctx belongs to: its clock, which
// origo.Config.Clock sets and tests freeze or move with origotest.FreezeTime, or
// time.Now when the app has none or ctx does not come from the app. The ctx of an
// invocation does, and so do that of an MCP resource or prompt and that of a
// request in web.Config.Middleware.
//
// Read the time of the domain through Now, such as a due date or a timestamp,
// so a test can set it. Timeouts and deadlines keep time.Now: a frozen clock
// would never let them expire.
func Now(ctx context.Context) time.Time {
	if v, ok := AppValue(ctx, channel.ClockKey{}); ok {
		return v.(func() time.Time)()
	}
	if ctx != nil {
		// Channel callbacks that are not invocations, such as MCP resources.
		if now, ok := ctx.Value(channel.ClockKey{}).(func() time.Time); ok {
			return now()
		}
	}
	return time.Now()
}
