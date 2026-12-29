package migrate

import (
	"reflect"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/channel"
)

// The module adds the commands to an app that sets origo.Config.Migrations or Seeders.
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

// ReadConfig is called by origo.
func (o *Options) ReadConfig(_ channel.Key, of func(reflect.Type) any) {
	cfg := of(reflect.TypeFor[origo.Config]()).(*origo.Config)
	if cfg.Migrations != nil {
		o.Migrations = append(cfg.Migrations, o.Migrations...)
	}
	if cfg.Seeders != nil {
		o.Seeders = append(cfg.Seeders, o.Seeders...)
	}
}
