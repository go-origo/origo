package cron

import (
	"time"

	"github.com/go-origo/origo/core"
)

// CronOptions adds the cron settings to an App's chains as methods. Embed it
// next to core.Core:
//
//	type App struct {
//		core.Core[App]
//		cron.CronOptions[App]
//	}
//
//	app.Cron("0 9 * * *").CronLocation(rome).Overlap(false).Command(sendDigest)
//
// Apps built on core.App can use Set(cron.Location, loc) and Set(cron.Overlap, b) instead.
type CronOptions[S any] struct{ core.Ext[S] }

// CronLocation overrides Config.Location for the job or branch; see the Location key.
func (o *CronOptions[S]) CronLocation(loc *time.Location) *S { return o.Set(Location, loc) }

// Overlap overrides Config.Overlap for the job or branch; see the Overlap key.
func (o *CronOptions[S]) Overlap(allow bool) *S { return o.Set(Overlap, allow) }
