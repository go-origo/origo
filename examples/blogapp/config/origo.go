// Package config holds the settings of every channel. Environment variables
// such as APP_NAME and HTTP_ADDR override them: see .env.example.
package config

import (
	"github.com/go-origo/origo"
	"github.com/go-origo/origo/cli"
	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/web"
)

// Version is the app's version. Commands read it, after APP_VERSION, with
// origo.AppOf(ctx).
const Version = "0.1.0"

// Origo configures the app. Channels lists everything that can call it.
func Origo() origo.Config {
	return origo.Config{
		Name:    "blogapp",
		Version: Version,
		Channels: []core.Channel{
			web.New(web.Config{Addr: "127.0.0.1:8080", Docs: &web.DocsConfig{}}),
			cli.New(cli.Config{}),
		},
	}
}
