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
// Package cron makes them; pass them to CRON.
type CronOption struct{ s setting }

// ChannelOption configures the chain of a channel that lives outside this module. The package
// of the channel gives it a type of its own, such as queue.JobOption, for Ext.Connect.
type ChannelOption struct{ s setting }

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

// NewChannelOption makes a ChannelOption that stores value under key, for Info.Value.
func NewChannelOption(_ channel.Key, key, value any) ChannelOption {
	return ChannelOption{setting{key, value}}
}

type listenKey struct{}

// NewListenOption makes the ChannelOption with which the job of a chain also runs when event
// is dispatched, for queue.When. A chain can have more than one.
func NewListenOption(_ channel.Key, event EventSpec) ChannelOption {
	return ChannelOption{setting{listenKey{}, event}}
}

func (o HTTPOption) setting() setting    { return o.s }
func (o CLIOption) setting() setting     { return o.s }
func (o MCPOption) setting() setting     { return o.s }
func (o CronOption) setting() setting    { return o.s }
func (o ChannelOption) setting() setting { return o.s }

func settings[O interface{ setting() setting }](opts []O) []setting {
	s := make([]setting, len(opts))
	for i, o := range opts {
		s[i] = o.setting()
	}
	return s
}
