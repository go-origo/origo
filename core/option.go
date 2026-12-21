package core

import "github.com/go-origo/origo/internal/channel"

type setting struct{ key, value any }

// HTTPOption configures the HTTP route of a chain, such as web.MaxBody(10 << 20).
// Package web makes them; pass them to HTTP.
type HTTPOption struct{ s setting }

// CLIOption configures the CLI command of a chain, such as cli.Confirm("Delete?").
// Package cli makes them; pass them to CLI.
type CLIOption struct{ s setting }

// MCPOption configures the MCP tool of a chain, such as mcp.Annotations(...).
// Package mcp makes them; pass them to MCP.
type MCPOption struct{ s setting }

// CronOption configures the cron job of a chain, such as cron.Overlap(true).
// Package cron makes them; pass them to Cron.
type CronOption struct{ s setting }

// QueueOption configures the queued job of a chain, such as queue.Attempts(3).
// Package queue makes them; pass them to Queue.
type QueueOption struct{ s setting }

// NewHTTPOption makes an HTTPOption that stores value under key, for Info.Value.
func NewHTTPOption(_ channel.Key, key, value any) HTTPOption {
	return HTTPOption{setting{key, value}}
}

// NewCLIOption makes a CLIOption that stores value under key, for Info.Value.
func NewCLIOption(_ channel.Key, key, value any) CLIOption { return CLIOption{setting{key, value}} }

// NewMCPOption makes an MCPOption that stores value under key, for Info.Value.
func NewMCPOption(_ channel.Key, key, value any) MCPOption { return MCPOption{setting{key, value}} }

// NewCronOption makes a CronOption that stores value under key, for Info.Value.
func NewCronOption(_ channel.Key, key, value any) CronOption {
	return CronOption{setting{key, value}}
}

// NewQueueOption makes a QueueOption that stores value under key, for Info.Value.
func NewQueueOption(_ channel.Key, key, value any) QueueOption {
	return QueueOption{setting{key, value}}
}

func (o HTTPOption) setting() setting  { return o.s }
func (o CLIOption) setting() setting   { return o.s }
func (o MCPOption) setting() setting   { return o.s }
func (o CronOption) setting() setting  { return o.s }
func (o QueueOption) setting() setting { return o.s }

func settings[O interface{ setting() setting }](opts []O) []setting {
	s := make([]setting, len(opts))
	for i, o := range opts {
		s[i] = o.setting()
	}
	return s
}
