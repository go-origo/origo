package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
)

// takeFlag removes the flag name (as -name v, --name v, -name=v or --name=v)
// from args and returns its value, whether it was there, and the other args.
func takeFlag(args []string, name string) (value string, found bool, rest []string) {
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			return value, found, append(rest, args[i:]...)
		}
		flagName, v, hasValue := strings.Cut(strings.TrimPrefix(strings.TrimPrefix(a, "-"), "-"), "=")
		if !strings.HasPrefix(a, "-") || flagName != name {
			rest = append(rest, a)
			continue
		}
		found = true
		if !hasValue && i+1 < len(args) {
			i++
			v = args[i]
		}
		value = v
	}
	return value, found, rest
}

// openapiTS runs "openapi:dump --ts file": the app writes its OpenAPI document,
// then openapi-typescript turns it into TypeScript types, through the first of
// bunx, pnpm dlx and npx that is installed and works. handled is false without
// --ts, for the app to answer.
func openapiTS(ctx context.Context, dir, pkg string, args []string, e env) (code int, handled bool) {
	ts, found, rest := takeFlag(args, "ts")
	if !found {
		return 0, false
	}
	if ts == "" {
		return failOpenAPI(e, "--ts needs a file, such as --ts web/src/api.d.ts"), true
	}
	runners := tsRunners()
	if len(runners) == 0 {
		return failOpenAPI(e, "--ts runs openapi-typescript through bunx, pnpm dlx or npx, and none is in PATH: install Bun, pnpm or Node.js"), true
	}
	spec, _, _ := takeFlag(rest, "o")
	if spec == "" {
		tmp, err := os.MkdirTemp("", "origo-openapi-")
		if err != nil {
			return failOpenAPI(e, "%v", err), true
		}
		defer func() { _ = os.RemoveAll(tmp) }()
		spec = filepath.Join(tmp, "openapi.json")
		rest = append(rest, "-o", spec)
	}
	bin, cleanup, err := e.build(ctx, dir, pkg, e.stderr)
	if err != nil {
		_, _ = fmt.Fprintf(e.stderr, "origo: %v\n", err)
		return 1, true
	}
	if cleanup != nil {
		defer cleanup()
	}
	if code := runChild(ctx, dir, bin, append([]string{"openapi:dump"}, rest...), e); code != 0 {
		return code, true
	}
	var failed []string
	for _, r := range runners {
		args := slices.Concat(r.args[1:], []string{"openapi-typescript", joinDir(dir, spec), "-o", joinDir(dir, ts)})
		cmd := exec.CommandContext(ctx, r.path, args...) //nolint:gosec // G204: a package runner from PATH on the paths the user gave
		cmd.Dir = dir
		cmd.Stdout, cmd.Stderr = e.stderr, e.stderr
		err := cmd.Run()
		if err == nil {
			return 0, true
		}
		if ctx.Err() != nil {
			return failOpenAPI(e, "%v", ctx.Err()), true
		}
		failed = append(failed, fmt.Sprintf("%s: %v", strings.Join(r.args, " "), err))
		if len(failed) < len(runners) {
			_, _ = fmt.Fprintf(e.stderr, "origo openapi:dump: %s openapi-typescript failed (%v); trying the next runner\n", strings.Join(r.args, " "), err)
		}
	}
	return failOpenAPI(e, "openapi-typescript failed with every runner: %s", strings.Join(failed, "; ")), true
}

// tsRunner runs a package from the npm registry without installing it.
type tsRunner struct {
	path string
	args []string // as shown, the program first
}

// tsRunners lists the package runners in PATH, in the order --ts tries them.
func tsRunners() []tsRunner {
	var out []tsRunner
	for _, args := range [][]string{{"bunx"}, {"pnpm", "dlx"}, {"npx", "--yes"}} {
		if p, err := exec.LookPath(args[0]); err == nil {
			out = append(out, tsRunner{path: p, args: args})
		}
	}
	return out
}

func failOpenAPI(e env, format string, args ...any) int {
	_, _ = fmt.Fprintf(e.stderr, "origo openapi:dump: "+format+"\n", args...)
	return 2
}
