module github.com/go-origo/origo/examples/grpcapp

go 1.27

require (
	github.com/go-origo/origo v0.0.0
	github.com/go-origo/origo/grpc v0.0.0
	google.golang.org/grpc v1.84.0
	google.golang.org/protobuf v1.36.11
)

require (
	golang.org/x/net v0.62.0 // indirect
	golang.org/x/sys v0.49.0 // indirect
	golang.org/x/text v0.43.0 // indirect
	google.golang.org/genproto/googleapis/rpc v0.0.0-20260706201446-f0a921348800 // indirect
)

replace github.com/go-origo/origo => ../..

replace github.com/go-origo/origo/grpc => ../../grpc
