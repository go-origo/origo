package grpc

import "github.com/go-origo/origo/core"

// GRPCOptions adds the gRPC settings to an App's chains as methods. Embed it
// next to core.Core:
//
//	type App struct {
//		core.Core[App]
//		grpc.GRPCOptions[App]
//	}
//
//	svc.GRPC("Sync").AllowUnknownFields(true).Command(sync)
//
// Apps built on core.App can use Set(grpc.AllowUnknownFields, b) instead.
type GRPCOptions[S any] struct{ core.Ext[S] }

// AllowUnknownFields overrides Config.AllowUnknownFields for the method or
// branch; see the AllowUnknownFields key.
func (o *GRPCOptions[S]) AllowUnknownFields(allow bool) *S { return o.Set(AllowUnknownFields, allow) }
