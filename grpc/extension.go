package grpc

import (
	"context"

	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/channel"
)

// Services is the extension that lets an app serve commands as gRPC methods. Embed it in App,
// next to core.Core:
//
//	type App struct {
//		core.Core[App]
//		grpc.Services[App]
//	}
//
//	a.GRPC("todo.v1.Todos/Create").Command(todos.Create)
type Services[S any] struct{ core.Ext[S] }

// GRPC is a full method, such as "todo.v1.Todos/Create". Before Branch it is the service, such
// as "todo.v1.Todos", and commands in the branch name only the method: GRPC("Create").
func (s *Services[S]) GRPC(method string) *S { return s.Connect(channel.Key{}, "grpc", method) }

// WithGRPC adds a middleware that runs, and adds inputs and errors, only on gRPC.
func (s *Services[S]) WithGRPC[I any, L core.Failures](m func(context.Context, I, core.Next) core.Result[L]) *S {
	return s.WithChannel(channel.Key{}, "grpc", m)
}

// AllowUnknownFields overrides Config.AllowUnknownFields for the method or
// branch; see the AllowUnknownFields key.
func (s *Services[S]) AllowUnknownFields(allow bool) *S { return s.Set(AllowUnknownFields, allow) }
