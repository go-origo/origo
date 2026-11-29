// Package zone gives every command a time zone.
package zone

import (
	"time"

	"github.com/gowuwu/gowuwu"
)

// Current is the time zone of this call.
var Current = gowuwu.NewValue(func(c *gowuwu.Call) (*time.Location, error) {
	if set, ok := c.Find[zone](); ok { // the nearest setting
		return set.Location, nil
	}
	return time.UTC, nil
})

type zone struct{ *time.Location }

type Zones[S any] struct{ gowuwu.Ext[S] }

// DefaultZone sets the zone for everything below.
func (z *Zones[S]) DefaultZone(l *time.Location) *S { return z.Set(zone{l}) }

// Zone is c.Ext().Zone().
func (z Zones[S]) Zone() *time.Location {
	l, _ := Current.Get(z.Ctx())
	return l
}
