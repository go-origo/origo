package main

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os/exec"
	"slices"
	"strconv"
	"strings"

	"github.com/go-origo/origo/internal/channel"
	"github.com/go-origo/origo/internal/check"
	"github.com/go-origo/origo/internal/manifest"
)

const checkUsage = `usage: origo check [flags] [packages]

check finds mistakes in an origo app without running it: the origo analyzer
(unregistered commands, unclosed chains, model columns, ...) and go vet, on the
packages named (default ./...). With --app it also builds the app, runs its
manifest:dump, and checks the commands it describes, such as MCP tools without a
description; that runs the app's configuration and its modules' Start. With
--deploy it also runs the app's deploy:check, which reads the configuration
(from .env, or --env-file) as production would and reports what it lacks, such
as missing variables, the docs UI enabled or loopback-only hosts; it starts no
module and prints no value.

Errors fail the check (exit status 1); warnings fail it only with --strict.

Flags:
`

// checkReport is what --json prints.
type checkReport struct {
	OK          bool               `json:"ok"`
	Diagnostics []check.Diagnostic `json:"diagnostics"`
}

func checkCmd(ctx context.Context, dir, pkg string, args []string, e env) int {
	fs := flag.NewFlagSet("origo check", flag.ContinueOnError)
	fs.SetOutput(e.stderr)
	strict := fs.Bool("strict", false, "fail on warnings too")
	asJSON := fs.Bool("json", false, "print a JSON report")
	tags := fs.String("tag", "", "report only findings with one of these comma-separated tags, such as mcp,db")
	codes := fs.String("code", "", "report only findings with one of these comma-separated codes")
	app := fs.Bool("app", false, "also build the app and check its manifest")
	noVet := fs.Bool("no-vet", false, "skip go vet")
	deploy := fs.Bool("deploy", false, "also check the app's configuration for production (deploy:check)")
	envFile := fs.String("env-file", "", "with --deploy, read the environment from this file and the process instead of .env")
	fs.Usage = func() {
		_, _ = io.WriteString(e.stderr, checkUsage)
		fs.PrintDefaults()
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
	diags, err := check.Analyze(ctx, dir, patterns...)
	if err != nil {
		_, _ = fmt.Fprintf(e.stderr, "origo check: %v\n", err)
		return 2
	}
	if !*noVet {
		vet, err := check.Vet(ctx, dir, patterns...)
		if err != nil {
			_, _ = fmt.Fprintf(e.stderr, "origo check: %v\n", err)
			return 2
		}
		diags = append(diags, vet...)
	}
	if *app {
		m, err := appManifest(ctx, dir, pkg, e)
		if err != nil {
			_, _ = fmt.Fprintf(e.stderr, "origo check: --app: %v\n", err)
			return 2
		}
		diags = append(diags, check.Manifest(m)...)
	}
	if *deploy {
		found, err := deployDiags(ctx, dir, pkg, *envFile, e)
		if err != nil {
			_, _ = fmt.Fprintf(e.stderr, "origo check: --deploy: %v\n", err)
			return 2
		}
		diags = append(diags, found...)
	}
	diags = filterDiags(diags, split(*tags), split(*codes))
	slices.SortStableFunc(diags, func(a, b check.Diagnostic) int {
		return cmp.Or(cmp.Compare(a.File, b.File), cmp.Compare(a.Line, b.Line), cmp.Compare(a.Column, b.Column))
	})
	failed := slices.ContainsFunc(diags, func(d check.Diagnostic) bool {
		return d.Severity == check.SeverityError || *strict
	})
	if *asJSON {
		if diags == nil {
			diags = []check.Diagnostic{}
		}
		b, err := channel.MarshalJSON(checkReport{OK: !failed, Diagnostics: diags})
		if err != nil {
			_, _ = fmt.Fprintf(e.stderr, "origo check: %v\n", err)
			return 2
		}
		_, _ = fmt.Fprintf(e.stdout, "%s\n", b)
	} else {
		for _, d := range diags {
			if d.File == "" {
				_, _ = fmt.Fprintf(e.stdout, "%s %s: %s\n", d.Severity, d.Code, d.Message)
				continue
			}
			pos := fmt.Sprintf("%s:%d", d.File, d.Line)
			if d.Column > 0 {
				pos += ":" + strconv.Itoa(d.Column)
			}
			_, _ = fmt.Fprintf(e.stdout, "%s: %s %s: %s\n", pos, d.Severity, d.Code, d.Message)
		}
	}
	if failed {
		return 1
	}
	return 0
}

// appManifest builds the app and reads its manifest.
func appManifest(ctx context.Context, dir, pkg string, e env) (*manifest.Manifest, error) {
	out, err := appOutput(ctx, dir, pkg, e, "manifest:dump")
	if err != nil {
		return nil, err
	}
	return manifest.Decode(bytes.NewReader(out))
}

// appOutput builds the app and returns what it prints for args. The app runs as
// a child, never in origo's place, since origo reads its output. An exit status
// in ok is not an error.
func appOutput(ctx context.Context, dir, pkg string, e env, args ...string) ([]byte, error) {
	return appOutputOK(ctx, dir, pkg, e, nil, args...)
}

func appOutputOK(ctx context.Context, dir, pkg string, e env, ok []int, args ...string) ([]byte, error) {
	bin, cleanup, err := e.build(ctx, dir, pkg, e.stderr)
	if err != nil {
		return nil, err
	}
	if cleanup != nil {
		defer cleanup()
	}
	var out bytes.Buffer
	cmd := exec.CommandContext(ctx, bin, args...) //nolint:gosec // G204: runs the app binary origo just built, as go run does
	cmd.Dir = dir
	cmd.Stdout, cmd.Stderr = &out, e.stderr
	if err := cmd.Run(); err != nil {
		if exit, isExit := errors.AsType[*exec.ExitError](err); !isExit || !slices.Contains(ok, exit.ExitCode()) {
			return nil, fmt.Errorf("%s: %w", args[0], err)
		}
	}
	return out.Bytes(), nil
}

// deployDiags runs the app's deploy:check and returns its findings.
func deployDiags(ctx context.Context, dir, pkg, envFile string, e env) ([]check.Diagnostic, error) {
	args := []string{"deploy:check", "--json"}
	if envFile != "" {
		args = append(args, "--env-file", envFile)
	}
	out, err := appOutputOK(ctx, dir, pkg, e, []int{1}, args...)
	if err != nil {
		return nil, err
	}
	var report struct {
		Findings []struct {
			Code     string `json:"code"`
			Severity string `json:"severity"`
			Message  string `json:"message"`
		} `json:"findings"`
	}
	if err := channel.UnmarshalJSON(out, &report); err != nil {
		return nil, fmt.Errorf("deploy:check: %w", err)
	}
	var diags []check.Diagnostic
	for _, f := range report.Findings {
		sev := check.SeverityWarning
		if f.Severity == string(check.SeverityError) {
			sev = check.SeverityError
		}
		diags = append(diags, check.Diagnostic{Code: f.Code, Severity: sev, Tags: []string{"deploy"}, Message: f.Message})
	}
	return diags, nil
}

func split(list string) []string {
	var out []string
	for s := range strings.SplitSeq(list, ",") {
		if s = strings.TrimSpace(s); s != "" {
			out = append(out, s)
		}
	}
	return out
}

// filterDiags keeps the findings that have one of tags, when given, and one of
// codes, when given.
func filterDiags(diags []check.Diagnostic, tags, codes []string) []check.Diagnostic {
	return slices.DeleteFunc(diags, func(d check.Diagnostic) bool {
		if len(tags) > 0 && !slices.ContainsFunc(d.Tags, func(t string) bool { return slices.Contains(tags, t) }) {
			return true
		}
		return len(codes) > 0 && !slices.Contains(codes, d.Code)
	})
}
