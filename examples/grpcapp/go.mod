module github.com/gowuwu/gowuwu/examples/grpcapp

go 1.27

require (
	github.com/gowuwu/gowuwu v0.0.0
	github.com/gowuwu/gowuwu/grpc v0.0.0
	google.golang.org/grpc v1.84.0
	google.golang.org/protobuf v1.36.11
)

require (
	golang.org/x/net v0.57.0 // indirect
	golang.org/x/sys v0.47.0 // indirect
	golang.org/x/text v0.40.0 // indirect
	google.golang.org/genproto/googleapis/rpc v0.0.0-20260706201446-f0a921348800 // indirect
)

replace github.com/gowuwu/gowuwu => ../..

replace github.com/gowuwu/gowuwu/grpc => ../../grpc
