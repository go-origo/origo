package migrate

import (
	"github.com/go-origo/origo"
	"github.com/go-origo/origo/core"
)

// The module adds the commands to an app that sets Migrations or Seeders in Configure.
var _ = origo.Register(origo.Module[Options, Options]{
	Name:    "migrate",
	Default: Options{Disposable: []string{"local"}},
	Validate: func(o Options) error {
		_, err := o.check()
		return err
	},
	Start: func(o Options) (Options, error) { return o, nil },
	Setup: func(app *core.App, o Options) error {
		// Not set, which an empty list is not: the app may use Register or New.
		if o.Migrations == nil && o.Seeders == nil {
			return nil
		}
		return Register(app, o)
	},
})
