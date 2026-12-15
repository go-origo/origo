// Command blogapp runs the app on every channel bootstrap configures.
package main

import (
	"github.com/go-origo/origo"

	"github.com/go-origo/origo/examples/blogapp/bootstrap"
)

func main() { origo.Run(bootstrap.Options()) }
