//go:build !windows

package main

import "io"

// enableVT reports whether w's terminal reads escape sequences, as every
// terminal but the legacy Windows console does.
func enableVT(io.Writer) bool { return true }
