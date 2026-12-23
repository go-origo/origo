module github.com/go-origo/origo/session/redis

go 1.27

// Also needs github.com/go-origo/origo/session, which the workspace provides until
// it is released: see .github/workflows/release.yml.
require (
	github.com/go-origo/origo v0.4.0
	github.com/go-origo/origo/session v0.4.0
	github.com/redis/go-redis/v9 v9.24.1
)

require (
	github.com/cespare/xxhash/v2 v2.3.0 // indirect
	go.uber.org/atomic v1.12.0 // indirect
	golang.org/x/sys v0.50.0 // indirect
)
