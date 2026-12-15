package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/go-origo/origo/internal/channel"
	"github.com/go-origo/origo/internal/manifest"
)

const diffUsage = `usage: origo diff --against baseline.json [flags] [current.json]

diff compares the app's contract with a baseline that manifest:dump wrote, as
clients of the baseline see it: each binding of each channel by its method and
address, its inputs and outputs, and the events clients subscribe to. Without
current.json it builds the app and reads its manifest:dump.

Changes are breaking (a removed binding, a newly required input, a removed
field), unsupported (one diff does not classify, such as a changed type or
enum: check it yourself) or compatible (additions). Source positions,
ordering, descriptions and renamed functions are ignored.

Exit status: 1 for a breaking change (and an unsupported one with --strict),
2 when diff cannot compare.

In CI:

  origo manifest:dump -o api.json   # commit it with each contract change
  origo diff --against api.json

Flags:
`

func diffCmd(ctx context.Context, dir, pkg string, args []string, e env) int {
	set := flag.NewFlagSet("origo diff", flag.ContinueOnError)
	set.SetOutput(e.stderr)
	against := set.String("against", "", "the baseline manifest (required)")
	strict := set.Bool("strict", false, "fail on unsupported changes too")
	asJSON := set.Bool("json", false, "print a JSON report")
	set.Usage = func() {
		writeUsage(e.stderr, diffUsage, set)
	}
	if probed(set, e) {
		return 0
	}
	rest, code := parseFlags(set, args)
	if code >= 0 {
		return code
	}
	if *against == "" || len(rest) > 1 {
		set.Usage()
		return 2
	}
	old, err := readManifest(joinDir(dir, *against))
	if err != nil {
		return failDiff(e, "%v", err)
	}
	var cur *manifest.Manifest
	if len(rest) == 1 {
		cur, err = readManifest(joinDir(dir, rest[0]))
	} else {
		cur, err = appManifest(ctx, dir, pkg, e)
	}
	if err != nil {
		return failDiff(e, "%v", err)
	}
	r := manifest.Diff(old, cur)
	failed := r.Has(manifest.Breaking) || *strict && r.Has(manifest.Unsupported)
	if *asJSON {
		b, err := channel.MarshalJSON(struct {
			OK bool `json:"ok"`
			manifest.Report
		}{!failed, r})
		if err != nil {
			return failDiff(e, "%v", err)
		}
		_, _ = fmt.Fprintf(e.stdout, "%s\n", b)
	} else {
		writeDiff(e.stdout, styleFor(e.stdout), r)
	}
	if failed {
		return 1
	}
	return 0
}

func writeDiff(w io.Writer, s style, r manifest.Report) {
	if len(r.Changes) == 0 {
		_, _ = fmt.Fprintln(w, s.paint(s.ok, "no changes"))
		return
	}
	heading := map[manifest.Kind]string{manifest.Breaking: s.required, manifest.Unsupported: s.flagType, manifest.Compatible: s.ok}
	for _, k := range []manifest.Kind{manifest.Breaking, manifest.Unsupported, manifest.Compatible} {
		n := 0
		for _, c := range r.Changes {
			if c.Kind != k {
				continue
			}
			if n == 0 {
				_, _ = fmt.Fprintln(w, s.bold(heading[k], string(k)+":"))
			}
			n++
			_, _ = fmt.Fprintf(w, "  %s\n", c)
		}
	}
}

func readManifest(path string) (*manifest.Manifest, error) {
	f, err := os.Open(filepath.Clean(path))
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	m, err := manifest.Decode(f)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return m, nil
}

func failDiff(e env, format string, args ...any) int {
	_, _ = fmt.Fprintf(e.stderr, "origo diff: "+format+"\n", args...)
	return 2
}
