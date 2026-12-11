package web

import (
	"time"

	"github.com/go-origo/origo/core"
)

// HTTPOptions adds the web settings to an App's chains as methods. Embed it
// next to core.Core:
//
//	type App struct {
//		core.Core[App]
//		web.HTTPOptions[App]
//	}
//
//	app.HTTP("POST /imports").MaxBody(50 << 20).HTTPReadTimeout(5 * time.Minute).Command(importTodos)
//
// Each method is Set with the matching key, so apps built on core.App can use
// Set(web.MaxBody, n) and friends instead.
type HTTPOptions[S any] struct{ core.Ext[S] }

// MaxBody overrides Config.MaxBodyBytes; see the MaxBody key.
func (o *HTTPOptions[S]) MaxBody(bytes int64) *S { return o.Set(MaxBody, bytes) }

// HTTPReadTimeout overrides Config.ReadTimeout for the request body; see the ReadTimeout key.
func (o *HTTPOptions[S]) HTTPReadTimeout(d time.Duration) *S { return o.Set(ReadTimeout, d) }

// HTTPWriteTimeout overrides Config.WriteTimeout for the response; see the WriteTimeout key.
func (o *HTTPOptions[S]) HTTPWriteTimeout(d time.Duration) *S { return o.Set(WriteTimeout, d) }

// Undocumented leaves the command or branch out of the OpenAPI document; see the Undocumented key.
func (o *HTTPOptions[S]) Undocumented() *S { return o.Set(Undocumented, true) }
