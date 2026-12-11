// Package origotest builds an app from origo.Options without running it, for the
// tests of this repository. It stands in for the planned public testing package.
package origotest

import (
	"github.com/go-origo/origo"
	"github.com/go-origo/origo/internal/boot"
)

// New creates the app described by o and registers its routes. The app is built on
// first use, like any app.
func New[S any](o origo.Options[S]) *S {
	return boot.FromOptions(o).(*S)
}
