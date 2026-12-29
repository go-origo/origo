// Package config holds the todoapp settings: channels, auth and storage. Values come
// from environment variables with demo defaults.
package config

import (
	"cmp"
	"net/http"
	"os"
	"path/filepath"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/cli"
	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/cron"
	"github.com/go-origo/origo/examples/todoapp/todos"
	"github.com/go-origo/origo/examples/todoapp/ui"
	"github.com/go-origo/origo/mcp"
	"github.com/go-origo/origo/web"
	"github.com/go-origo/origo/ws"
)

// Version is the app's version. Commands read it, after APP_VERSION, with
// origo.AppOf(ctx).
const Version = "0.4.0"

// Origo configures the app. The MCP resources read from todo.
func Origo(todo *todos.Service) origo.Config {
	return origo.Config{
		Name:    "Todos",
		Version: Version,
		Channels: []core.Channel{
			web.New(web.Config{
				// loopback only: the demo tokens default to "ada" and "root"
				Addr:       cmp.Or(os.Getenv("TODOAPP_ADDR"), "127.0.0.1:8080"),
				Docs:       &web.DocsConfig{},
				Middleware: []func(http.Handler) http.Handler{ui.Middleware},
			}),
			cli.New(cli.Config{}),
			mcp.New(mcp.Config{
				Path:      "/mcp",
				Name:      "todoapp",
				Resources: MCPResources(todo, Version),
				Prompts:   MCPPrompts(),
			}),
			cron.New(cron.Config{}),
			ws.New(ws.Config{}),
		},
	}
}

// StorePath picks the todo store from TODOAPP_DB: unset for a per-user file, "memory"
// for no file, anything else as a path.
func StorePath() string {
	switch v := os.Getenv("TODOAPP_DB"); v {
	case "":
		// A per-user directory: a file in the shared temp dir is readable or replaceable by others.
		if dir, err := os.UserCacheDir(); err == nil {
			return filepath.Join(dir, "origo-todoapp", "todos.json") // the save creates the directory
		}
		return filepath.Join(os.TempDir(), "origo-todoapp.json")
	case "memory":
		return ""
	default:
		return v
	}
}
