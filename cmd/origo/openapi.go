package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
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
// then openapi-typescript, through bunx, turns it into TypeScript types. handled
// is false without --ts, for the app to answer.
func openapiTS(ctx context.Context, dir, pkg string, args []string, e env) (code int, handled bool) {
	ts, found, rest := takeFlag(args, "ts")
	if !found {
		return 0, false
	}
	if ts == "" {
		return failOpenAPI(e, "--ts needs a file, such as --ts web/src/api.d.ts"), true
	}
	bunx, err := exec.LookPath("bunx")
	if err != nil {
		return failOpenAPI(e, "--ts runs bunx openapi-typescript, and bunx is not in PATH: install bun from https://bun.sh"), true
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
	cmd := exec.CommandContext(ctx, bunx, "openapi-typescript", joinDir(dir, spec), "-o", joinDir(dir, ts)) //nolint:gosec // G204: bunx from PATH on the paths the user gave
	cmd.Dir = dir
	cmd.Stdout, cmd.Stderr = e.stderr, e.stderr
	if err := cmd.Run(); err != nil {
		return failOpenAPI(e, "bunx openapi-typescript: %v", err), true
	}
	return 0, true
}

func failOpenAPI(e env, format string, args ...any) int {
	_, _ = fmt.Fprintf(e.stderr, "origo openapi:dump: "+format+"\n", args...)
	return 2
}
