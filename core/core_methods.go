package core

import (
	"context"
	"net/http"
	"time"

	"github.com/go-origo/origo/openapi"
)

// Core repeats the methods of Ext. Otherwise they would be ambiguous in an App with extensions.

// HTTP sets the HTTP address or prefix.
func (c *Core[S]) HTTP(pattern string, opts ...HTTPOption) *S { return c.Ext.HTTP(pattern, opts...) }

// CLI sets the CLI address or prefix.
func (c *Core[S]) CLI(name string, opts ...CLIOption) *S { return c.Ext.CLI(name, opts...) }

// MCP sets the MCP address or prefix.
func (c *Core[S]) MCP(name string, opts ...MCPOption) *S { return c.Ext.MCP(name, opts...) }

// Cron sets the cron schedule expression.
func (c *Core[S]) Cron(spec string, opts ...CronOption) *S { return c.Ext.Cron(spec, opts...) }

// WS sets the WebSocket method name or prefix.
func (c *Core[S]) WS(name string) *S { return c.Ext.WS(name) }

// GRPC sets the gRPC method or service prefix.
func (c *Core[S]) GRPC(method string) *S { return c.Ext.GRPC(method) }

// Queue sets the name or prefix of a queued job.
func (c *Core[S]) Queue(name string, opts ...QueueOption) *S { return c.Ext.Queue(name, opts...) }

// On attaches the chain to a domain event so its Command runs as an in-process listener.
func (c *Core[S]) On(event EventSpec) *S { return c.Ext.On(event) }

// Events returns the app's event dispatcher.
func (c *Core[S]) Events() *Events { return c.Ext.Events() }

// Doc describes the command.
func (c *Core[S]) Doc(d Doc) *S { return c.Ext.Doc(d) }

// Set attaches metadata to the chain.
func (c *Core[S]) Set(key, value any) *S { return c.Ext.Set(key, value) }

// Chain adds several changes to a single chain.
func (c *Core[S]) Chain(f func(*App)) *S { return c.Ext.Chain(f) }

// Branch closes the chain with a branch.
func (c *Core[S]) Branch() *S { return c.Ext.Branch() }

// Before adds a hook before the command for every channel and Call.
func (c *Core[S]) Before[I any, L failures](f func(context.Context, I) (context.Context, Result[L])) *S {
	return c.Ext.Before(f)
}

// With adds middleware for every channel and Call.
func (c *Core[S]) With[I any, L failures](m func(context.Context, I, Next) Result[L]) *S {
	return c.Ext.With(m)
}

// WithHTTP adds HTTP middleware.
func (c *Core[S]) WithHTTP[I any, L failures](m func(context.Context, I, Next) Result[L]) *S {
	return c.Ext.WithHTTP(m)
}

// WithCLI adds CLI middleware.
func (c *Core[S]) WithCLI[I any, L failures](m func(context.Context, I, Next) Result[L]) *S {
	return c.Ext.WithCLI(m)
}

// WithMCP adds MCP middleware.
func (c *Core[S]) WithMCP[I any, L failures](m func(context.Context, I, Next) Result[L]) *S {
	return c.Ext.WithMCP(m)
}

// WithCron adds Cron middleware.
func (c *Core[S]) WithCron[I any, L failures](m func(context.Context, I, Next) Result[L]) *S {
	return c.Ext.WithCron(m)
}

// WithWS adds WebSocket middleware.
func (c *Core[S]) WithWS[I any, L failures](m func(context.Context, I, Next) Result[L]) *S {
	return c.Ext.WithWS(m)
}

// WithGRPC adds gRPC middleware.
func (c *Core[S]) WithGRPC[I any, L failures](m func(context.Context, I, Next) Result[L]) *S {
	return c.Ext.WithGRPC(m)
}

// WithQueue adds queue middleware.
func (c *Core[S]) WithQueue[I any, L failures](m func(context.Context, I, Next) Result[L]) *S {
	return c.Ext.WithQueue(m)
}

// Timeout sets a per-invocation deadline on the chain.
func (c *Core[S]) Timeout(d time.Duration) *S { return c.Ext.Timeout(d) }

// Command closes the chain with a typed command.
func (c *Core[S]) Command[I, O any, L failures](f func(context.Context, I) (O, Result[L])) *Command[I, O] {
	return c.Ext.Command(f)
}

// Handler closes the chain with a raw net/http handler on HTTP.
func (c *Core[S]) Handler(h http.Handler) { c.Ext.Handler(h) }

// Subscribe closes the chain with a client subscription to event authorized by f.
func (c *Core[S]) Subscribe[I, O any, L failures](event EventSpec, f func(context.Context, I) (O, Result[L])) {
	c.Ext.Subscribe(event, f)
}

// Resolver registers a function for an ext field.
func (c *Core[S]) Resolver[I, V any, L failures](name string, f func(context.Context, I) (V, Result[L])) {
	c.Ext.Resolver(name, f)
}

// Decorate registers a constant value resolver for an ext field.
func (c *Core[S]) Decorate[V any](name string, value V) { c.Ext.Decorate(name, value) }

// Type describes a type that reads its own text or JSON.
func (c *Core[S]) Type[T any](schema Schema) { c.Ext.Type[T](schema) }

// Rule registers a validation rule.
func (c *Core[S]) Rule[T any](name string, check func(v T, arg string) error) {
	c.Ext.Rule(name, check)
}

// OnBuild registers a command check. See Ext.OnBuild for Build reentrancy rules.
func (c *Core[S]) OnBuild(f func(*Info) error) { c.Ext.OnBuild(f) }

// OnOpenAPI registers an OpenAPI document hook. See Ext.OnOpenAPI for Build reentrancy rules.
func (c *Core[S]) OnOpenAPI(f func(*openapi.Document)) { c.Ext.OnOpenAPI(f) }
