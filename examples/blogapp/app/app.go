// Package app declares the app type: origo core plus the extensions it uses.
package app

import "github.com/go-origo/origo/core"

// App is the type every command is registered on.
type App struct {
	core.Core[App]
}
