// Package seam lets notificationtest record the deliveries of package notifications.
package seam

import "context"

// Fake receives deliveries instead of the channels.
type Fake struct {
	// Prepared is told of the notification behind the ID of a queued delivery, which
	// stores only its payload.
	Prepared func(id string, notifiable, notification any)
	// Deliver receives a notifications.Delivery and the payload of its channel. The
	// notifiable and the notification are nil for a queued delivery.
	Deliver func(ctx context.Context, delivery, payload, notifiable, notification any) error
}

// Set makes a *notifications.Config use f. Package notifications defines it.
var Set func(cfg any, f *Fake)
