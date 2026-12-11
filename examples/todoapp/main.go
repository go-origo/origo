// Command todoapp demonstrates a complete origo multi-channel application serving HTTP
// (with OpenAPI and mounted MCP), CLI, stdio MCP, WebSocket and cron from one command
// graph. The app is described in bootstrap, config and routes.
package main

import (
	"github.com/go-origo/origo"
	"github.com/go-origo/origo/examples/todoapp/bootstrap"
)

func main() { origo.Run(bootstrap.Options()) }
