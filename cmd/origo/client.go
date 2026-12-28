package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"

	"github.com/go-origo/origo/internal/manifest"
	"github.com/go-origo/origo/internal/tsclient"
)

const clientUsage = `usage: origo client:ts -o file.ts [--check] [--force]

client:ts builds the app and writes a TypeScript client of its HTTP commands:
one file without dependencies, with the types of every input, result and
declared error. In the frontend:

  import { createClient } from "./api"

  const api = createClient({ baseUrl: "http://localhost:8080" })
  const res = await api.todos.create({ title: "Buy milk" }) // todos.Service.Create
  if (res.ok) console.log(res.data.id)
  else if (res.error.code === "invalid_input") console.log(res.error.errors)

The call is client.<package>.<function>; the package is the last element of its
import path. Set OperationID in core.Doc to name a function literal, or one of two
functions with the same name.

A call returns { ok: true, data } or { ok: false, error } and never throws: a
request without an answer has the code "network". A stream command gives an
async iterator of such results. Raw handlers and commands with web.Undocumented
are left out. An object inside an input requires each of its fields, also those
the API would accept without: give a field omitzero to make it optional.

An integer is a number, which JavaScript holds exactly up to 2^53: give larger
IDs, such as Snowflake ones, a string field.

A file that client:ts did not write is replaced only with --force.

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
	force := set.Bool("force", false, "replace the file even if client:ts did not write it")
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
		if old, err := os.ReadFile(filepath.Clean(path)); err != nil || !sameLines(old, src) {
			return failClient(e, "%s is out of date: run origo client:ts -o %s", *out, *out)
		}
		return 0
	}
	changed, err := writeClient(path, m, *force)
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
// that the frontend's own watcher sees only real changes, and never half a file. A file
// that is not a client it replaces only with force.
func writeClient(path string, m *manifest.Manifest, force bool) (changed bool, err error) {
	src, err := tsclient.Generate(m)
	if err != nil {
		return false, err
	}
	if old, err := os.ReadFile(filepath.Clean(path)); err == nil {
		if sameLines(old, src) {
			return false, nil
		}
		if !force && len(old) > 0 && !bytes.HasPrefix(old, []byte(tsclient.Mark)) {
			return false, fmt.Errorf("%s was not written by origo client:ts: give another file, or replace it with origo client:ts --force", path)
		}
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil { //nolint:gosec // G301: a directory of the frontend's source code
		return false, err
	}
	tmp, err := os.CreateTemp(dir, ".origo-client-*")
	if err != nil {
		return false, err
	}
	defer func() {
		if err != nil {
			_ = os.Remove(tmp.Name())
		}
	}()
	_, werr := tmp.Write(src)
	// Source code is meant to be read and committed; CreateTemp makes a private file.
	if err := errors.Join(werr, tmp.Chmod(0o644), tmp.Close()); err != nil {
		return false, err
	}
	return true, os.Rename(tmp.Name(), path)
}

// sameLines compares a client on disk, which Git may check out with CRLF, with src.
func sameLines(old, src []byte) bool {
	return bytes.Equal(bytes.ReplaceAll(old, []byte("\r\n"), []byte("\n")), src)
}

func failClient(e env, format string, args ...any) int {
	_, _ = fmt.Fprintf(e.stderr, "origo client:ts: "+format+"\n", args...)
	return 1
}
