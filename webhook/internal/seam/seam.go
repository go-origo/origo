// Package seam lets webhooktest replace what package webhook does with a sent event.
package seam

import (
	"context"
	"net/netip"
)

// Fake receives events instead of the database.
type Fake struct {
	// Record receives the owner, the type and the data of an event, after the commit of a
	// transaction.
	Record func(ctx context.Context, owner, event string, data any) error
	// Lookup resolves the hosts of endpoints.
	Lookup func(ctx context.Context, host string) ([]netip.Addr, error)
}

// Set makes a *webhook.Config use f. Package webhook defines it.
var Set func(cfg any, f *Fake)
