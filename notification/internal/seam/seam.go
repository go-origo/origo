// Package seam is what the packages of the notification module share with package
// notification without exporting it.
package seam

import (
	"context"
	"errors"
	"net/netip"
	"net/url"
	"time"

	"github.com/go-origo/origo/internal/safehttp"
)

// Item is a delivery with its message. The fields are of the types of package notification
// and of the app.
type Item struct {
	Delivery     any
	User         any
	Notification any
	To           any
	Message      any
}

// Fake receives the deliveries instead of the channels and the queue.
type Fake struct {
	Send func(ctx context.Context, i Item) error
	// Queue is called after the commit of a transaction.
	Queue func(ctx context.Context, i Item) error
}

// Set makes a *notification.Config use f. Package notification defines it.
var Set func(cfg any, f *Fake)

// State is what the channels need of the module.
type State struct {
	// Defaults holds the URL of notification.DefaultRoute for each channel.
	Defaults     map[string]string
	AllowPrivate bool
	Timeout      time.Duration
	Client       *safehttp.Client
	Faked        bool
}

// From returns the State of the app of ctx. Package notification defines it.
var From func(ctx context.Context) (State, error)

// ErrPrivate is the error of CheckURL for an address that is not public.
var ErrPrivate = errors.New("the host is not on a public address (NOTIFICATION_ALLOW_PRIVATE allows it)")

// CheckURL reports why no request may go to raw, which its errors never quote. It resolves no
// name: the client checks the address of each connection.
func CheckURL(raw string, private bool) error {
	u, err := url.Parse(raw)
	switch {
	case err != nil || u.Hostname() == "" || u.Scheme != "https" && u.Scheme != "http":
		return errors.New("it must be a URL such as https://example.com/hook")
	case u.User != nil:
		return errors.New("the URL must not contain credentials")
	case u.Scheme == "http" && !private:
		return errors.New("the URL must use https (NOTIFICATION_ALLOW_PRIVATE allows http)")
	}
	if a, err := netip.ParseAddr(u.Hostname()); err == nil && !private && !safehttp.Public(a) {
		return ErrPrivate
	}
	return nil
}
