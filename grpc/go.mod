module github.com/go-origo/origo/grpc

go 1.27

require (
	github.com/go-origo/origo v0.0.0-20261205122445-e69abd41100c
	google.golang.org/genproto/googleapis/rpc v0.0.0-20260706201446-f0a921348800
	google.golang.org/grpc v1.84.0
	google.golang.org/protobuf v1.36.11
)

require (
	golang.org/x/net v0.57.0 // indirect
	golang.org/x/sys v0.47.0 // indirect
	golang.org/x/text v0.40.0 // indirect
)

replace github.com/go-origo/origo => ..
