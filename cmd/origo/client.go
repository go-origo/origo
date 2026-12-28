package main

import (
	"bytes"
	"context"
	"flag"
	"fmt"
	"os"
	"path/filepath"

	"github.com/go-origo/origo/internal/manifest"
	"github.com/go-origo/origo/internal/tsclient"
)

const clientUsage = `usage: origo client:ts -o file.ts [--check]

client:ts builds the app and writes a TypeScript client of its HTTP commands:
one file without dependencies, with the types of every input, result and
declared error. In the frontend:

  import { createClient } from "./api"

  const api = createClient({ baseUrl: "http://localhost:8080" })
  const res = await api.todos.create({ title: "Buy milk" }) // todos.Service.Create
  if (res.ok) console.log(res.data.id)
  else if (res.error.code === "invalid_input") console.log(res.error.errors)

A call returns { ok: true, data } or { ok: false, error } and never throws: a
request without an answer has the code "network". A stream command gives an
async iterator of such results. Set OperationID in core.Doc to name a function
literal, or one of two functions with the same name. Raw handlers and commands
with web.Undocumented are left out.

The client sends cookies, for sessions. When the frontend has another origin
than the API, the API must allow that origin and credentials with CORS.

"origo dev --client=file.ts" keeps the file up to date.

Flags:
`

func clientCmd(ctx context.Context, dir, pkg string, args []string, e env) int {
	set := flag.NewFlagSet("origo client:ts", flag.ContinueOnError)
	set.SetOutput(e.stderr)
	out := set.String("o", "", "write the client to this `file` (required)")
	check := set.Bool("check", false, "write nothing, and fail when the file is out of date, for CI")
	set.Usage = func() {
		writeUsage(e.stderr, clientUsage, set)
	}
	if probed(set, e) {
		return 0
	}
	rest, code := parseFlags(set, args)
	if code >= 0 {
		return code
	}
	if *out == "" || len(rest) > 0 {
		set.Usage()
		return 2
	}
	m, err := appManifest(ctx, dir, pkg, e)
	if err != nil {
		return failClient(e, "%v", err)
	}
	path := joinDir(dir, *out)
	if *check {
		src, err := tsclient.Generate(m)
		if err != nil {
			return failClient(e, "%v", err)
		}
		if old, err := os.ReadFile(filepath.Clean(path)); err != nil || !bytes.Equal(old, src) {
			return failClient(e, "%s is out of date: run origo client:ts -o %s", *out, *out)
		}
		return 0
	}
	changed, err := writeClient(path, m)
	if err != nil {
		return failClient(e, "%v", err)
	}
	if changed {
		_, _ = fmt.Fprintf(e.stdout, "wrote %s\n", path)
	} else {
		_, _ = fmt.Fprintf(e.stdout, "%s is up to date\n", path)
	}
	return 0
}

// writeClient writes the client of m to path, unless the file already holds it, so
// that the frontend's own watcher sees only real changes.
func writeClient(path string, m *manifest.Manifest) (changed bool, err error) {
	src, err := tsclient.Generate(m)
	if err != nil {
		return false, err
	}
	if old, err := os.ReadFile(filepath.Clean(path)); err == nil && bytes.Equal(old, src) {
		return false, nil
	}
	return true, os.WriteFile(path, src, 0o644) //nolint:gosec // G306: source code meant to be read and committed
}

func failClient(e env, format string, args ...any) int {
	_, _ = fmt.Fprintf(e.stderr, "origo client:ts: "+format+"\n", args...)
	return 1
}
