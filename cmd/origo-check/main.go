// Command origo-check statically analyzes origo applications for unregistered
// commands and unclosed registration chains. It invokes the Go toolchain, so
// run it on modules you trust, as you would with go build.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
)

func main() {
	os.Exit(run(context.Background(), os.Args[1:], "", os.Stderr))
}

func run(ctx context.Context, args []string, dir string, stderr io.Writer) int {
	fs := flag.NewFlagSet("origo-check", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		_, _ = fmt.Fprintln(stderr, "usage: origo-check [packages...]")
	}
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	patterns := fs.Args()
	if len(patterns) == 0 {
		patterns = []string{"./..."}
	}
	diags, err := analyze(ctx, dir, patterns...)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "origo-check: %v\n", err)
		return 2
	}
	for _, d := range diags {
		_, _ = fmt.Fprintln(stderr, d.String())
	}
	if len(diags) > 0 {
		return 1
	}
	return 0
}
