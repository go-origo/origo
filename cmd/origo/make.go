package main

import (
	"flag"
	"fmt"
	"io"
	"strings"

	"github.com/go-origo/origo/internal/scaffold"
)

const makeCommandUsage = `usage: origo make:command [flags] <package>.<Name>

make:command writes a command and its parity test in the package directory,
relative to the module root (todos.Complete writes todos/complete.go and
todos/complete_test.go), then prints the line that registers it in
routes.Register. It never overwrites a file, nor reuses a name the package
declares.

Flags:
`

func makeCommandCmd(dir string, args []string, e env) int {
	set := flag.NewFlagSet("origo make:command", flag.ContinueOnError)
	set.SetOutput(e.stderr)
	with := set.String("with", strings.Join(scaffold.DefaultChannels, ","), "the channels to bind it to, some of "+strings.Join(scaffold.CommandChannels, ","))
	summary := set.String("summary", "", `what it does, completing "<Name> ...", such as "marks a todo as done"`)
	dryRun := set.Bool("dry-run", false, "list the files without writing them")
	set.Usage = func() {
		_, _ = io.WriteString(e.stderr, makeCommandUsage)
		set.PrintDefaults()
	}
	rest, code := parseFlags(set, args)
	if code >= 0 {
		return code
	}
	if len(rest) != 1 {
		set.Usage()
		return 2
	}
	m, err := scaffold.FindModule(dir)
	if err != nil {
		return failMake(e, "make:command", err)
	}
	plan, err := scaffold.NewCommand(m, scaffold.MakeCommand{Ref: rest[0], With: split(*with), Summary: *summary})
	if err != nil {
		return failMake(e, "make:command", err)
	}
	return writePlan(e, "make:command", plan, m.Root, *dryRun)
}

// writePlan writes plan under root, or only lists it with dryRun, then prints
// what comes next.
func writePlan(e env, cmd string, plan *scaffold.Plan, root string, dryRun bool) int {
	if dryRun {
		if err := plan.Check(root); err != nil {
			return failMake(e, cmd, err)
		}
		plan.Print(e.stdout)
		return 0
	}
	if err := plan.Write(root); err != nil {
		return failMake(e, cmd, err)
	}
	plan.Print(e.stdout)
	if plan.Next != "" {
		_, _ = fmt.Fprintf(e.stdout, "\n%s", plan.Next)
	}
	return 0
}

func failMake(e env, cmd string, err error) int {
	_, _ = fmt.Fprintf(e.stderr, "origo %s: %v\n", cmd, err)
	return 1
}
