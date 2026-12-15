package core

import (
	"context"
	"time"

	"github.com/go-origo/origo/internal/channel"
)

// Now returns the current time of the app ctx belongs to: its clock, which
// origo.Config.Clock sets and tests freeze or move with origotest.FreezeTime, or
// time.Now when the app has none or ctx comes from outside an invocation.
//
// Read the time of the domain through Now, such as a due date or a timestamp,
// so a test can set it. Timeouts and deadlines keep time.Now: a frozen clock
// would never let them expire.
func Now(ctx context.Context) time.Time {
	if v, ok := AppValue(ctx, channel.ClockKey{}); ok {
		return v.(func() time.Time)()
	}
	return time.Now()
}
