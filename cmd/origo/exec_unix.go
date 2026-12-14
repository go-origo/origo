//go:build unix

package main

import (
	"context"
	"fmt"
	"os"
	"syscall"
)

// runApp replaces origo with the app, as exec does in a shell: the app gets every
// signal, once, the terminal, and its exit status is origo's. It returns only
// when the exec fails.
func runApp(_ context.Context, dir, bin string, args []string, e env) int {
	if err := os.Chdir(dir); err != nil {
		_, _ = fmt.Fprintf(e.stderr, "origo: %v\n", err)
		return 1
	}
	err := syscall.Exec(bin, append([]string{bin}, args...), os.Environ()) //nolint:gosec // G204: runs the app binary origo just built, as go run does
	_, _ = fmt.Fprintf(e.stderr, "origo: run %s: %v\n", bin, err)
	return 1
}
