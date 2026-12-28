package main

import (
	"cmp"
	"context"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/go-origo/origo/internal/scaffold"
)

const newUsage = `usage: origo new [flags] <dir>

new creates an origo app in dir, which must not exist or be empty. By default it is
a complete API that needs no server and no account: HTTP and CLI, users who register
and log in, a database (SQLite, or PostgreSQL once DATABASE_URL says so), sessions,
cache, mail that goes to the log and files on disk. --with lists something else, and
--minimal is one example command on HTTP, CLI and MCP. origo add adds the rest later.

It then fetches the modules at the version this origo was built from, or that of
--origo-version, writes .env with generated keys and makes dir a Git repository,
unless it is in one. A version older than a feature lacks its module: leave it out
with --with or --minimal.

Features of --with:
`

func newCmd(ctx context.Context, dir string, args []string, e env) int {
	set := flag.NewFlagSet("origo new", flag.ContinueOnError)
	set.SetOutput(e.stderr)
	with := set.String("with", strings.Join(scaffold.Preset, ","), "add only these features and those they need")
	minimal := set.Bool("minimal", false, "write only an example command with its test")
	noInstall := set.Bool("no-install", false, "do not run go get, go mod tidy or git init")
	module := set.String("module", "", "the module path (default: the directory's name)")
	origoVersion := set.String("origo-version", "", "the origo version go.mod requires (default: this origo's)")
	replace := set.String("replace", "", "point go.mod at the origo checkout in this directory")
	dryRun := set.Bool("dry-run", false, "list the files without writing them")
	set.Usage = func() {
		writeUsage(e.stderr, newUsage+featureList()+"\nFlags:\n", set)
	}
	if probed(set, e) {
		return 0
	}
	rest, code := parseFlags(set, args)
	if code >= 0 {
		return code
	}
	if len(rest) != 1 {
		set.Usage()
		return 2
	}
	target, err := filepath.Abs(joinDir(dir, rest[0]))
	if err != nil {
		return failNew(e, err)
	}
	p := scaffold.Project{
		Name: filepath.Base(target), Module: *module,
		Version: cmp.Or(*origoVersion, version()), Minimal: *minimal, Now: e.now(),
	}
	set.Visit(func(f *flag.Flag) {
		if f.Name == "with" {
			p.With = split(*with)
		}
	})
	if *replace != "" {
		abs, err := filepath.Abs(joinDir(dir, *replace))
		if err != nil {
			return failNew(e, err)
		}
		if _, err := os.Stat(filepath.Join(abs, "go.mod")); err != nil {
			return failNew(e, fmt.Errorf("--replace %s: not a module: %w", *replace, err))
		}
		p.Replace = abs
	}
	plan, err := scaffold.NewProject(p)
	if err != nil {
		return failNew(e, err)
	}
	if err := emptyDir(target); err != nil {
		return failNew(e, err)
	}
	if *dryRun {
		printPlan(e.stdout, plan)
		return 0
	}
	if err := plan.Write(target); err != nil {
		return failNew(e, err)
	}
	printPlan(e.stdout, plan)
	next := plan.Next
	if *noInstall {
		next = goCommands(plan.Run) + next
	} else {
		if left := e.install(ctx, "new", target, plan); left != nil {
			next, code = goCommands(left)+next, 1
		}
		gitInit(ctx, target, e)
	}
	if here, err := filepath.Abs(dir); err != nil || here != target {
		next = "cd " + rest[0] + "\n" + next
	}
	s := styleFor(e.stdout)
	_, _ = fmt.Fprintf(e.stdout, "\n%s\n%s", s.bold("", "Next:"), s.next(indent(next)))
	return max(code, 0)
}

// gitInit makes dir a Git repository, unless it is in one. The app works without, so a
// failure is only reported.
func gitInit(ctx context.Context, dir string, e env) {
	for d := dir; ; d = filepath.Dir(d) {
		if _, err := os.Lstat(filepath.Join(d, ".git")); err == nil {
			return
		}
		if filepath.Dir(d) == d {
			break
		}
	}
	cmd := exec.CommandContext(ctx, "git", "init", "--quiet")
	cmd.Dir, cmd.Stdout, cmd.Stderr = dir, e.stderr, e.stderr
	_, _ = fmt.Fprintln(e.stdout, "run git init")
	if err := cmd.Run(); err != nil {
		_, _ = fmt.Fprintf(e.stderr, "origo new: git init: %v\n", err)
	}
}

func failNew(e env, err error) int {
	_, _ = fmt.Fprintf(e.stderr, "origo new: %v\n", err)
	return 1
}

// emptyDir reports an error unless dir does not exist or is an empty directory.
func emptyDir(dir string) error {
	entries, err := os.ReadDir(dir)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil
	case err != nil:
		return err
	case len(entries) > 0:
		return fmt.Errorf("%s is not empty", dir)
	}
	return nil
}

// parseFlags parses flags before and after the arguments, so "origo new demo
// --with=cli" works as "origo new --with=cli demo". The code is -1 to go on.
func parseFlags(set *flag.FlagSet, args []string) ([]string, int) {
	var rest []string
	for {
		if err := set.Parse(args); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				return nil, 0
			}
			return nil, 2
		}
		if set.NArg() == 0 {
			return rest, -1
		}
		rest = append(rest, set.Arg(0))
		args = set.Args()[1:]
	}
}

func joinDir(dir, p string) string {
	if filepath.IsAbs(p) {
		return p
	}
	return filepath.Join(dir, p)
}

func indent(s string) string {
	var b strings.Builder
	for line := range strings.Lines(s) {
		b.WriteString("  " + line)
	}
	return b.String()
}
