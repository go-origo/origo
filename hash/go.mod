module github.com/go-origo/origo/hash

go 1.27

require (
	github.com/go-origo/origo v0.0.0-00010101000000-000000000000
	golang.org/x/crypto v0.61.0
)

require golang.org/x/sys v0.51.0 // indirect

// Until the module API is in a tagged root release. See CONTRIBUTING.md, "Releasing the Go modules".
replace github.com/go-origo/origo => ..
