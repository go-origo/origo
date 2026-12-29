package main

import (
	"flag"
	"fmt"
	"strings"

	"github.com/go-origo/origo/internal/scaffold"
)

// writePlan writes plan under root, or only lists it with dryRun, then prints
// what comes next, or with register adds it to the app's files.
func writePlan(e env, cmd string, plan *scaffold.Plan, root string, dryRun, register bool) int {
	next := plan.Next
	if register {
		if err := plan.Register(root); err != nil {
			return failMake(e, cmd, err)
		}
		next = ""
	}
	if dryRun {
		if err := plan.Check(root); err != nil {
			return failMake(e, cmd, err)
		}
		printPlan(e.stdout, plan)
		return 0
	}
	if err := plan.Write(root); err != nil {
		return failMake(e, cmd, err)
	}
	printPlan(e.stdout, plan)
	if next != "" {
		_, _ = fmt.Fprintf(e.stdout, "\n%s", styleFor(e.stdout).next(next))
	}
	return 0
}

func failMake(e env, cmd string, err error) int {
	_, _ = fmt.Fprintf(e.stderr, "origo %s: %v\n", cmd, err)
	return 1
}

const makeMigrationUsage = `usage: origo make:migration [flags] <name>

make:migration writes a migration named after the current UTC time and name,
such as database/migrations/2026_12_14_101500_create_posts_table.go, then prints
the entry to add to migrations.All, which --register adds instead.
create_<table>_table creates the table,
add_<...>_to_<table>_table changes it; --create and --table name the table
for any other name.

Flags:
`

func makeMigrationCmd(dir string, args []string, e env) int {
	set := flag.NewFlagSet("origo make:migration", flag.ContinueOnError)
	set.SetOutput(e.stderr)
	into := set.String("dir", "database/migrations", "the migrations package, relative to the module root")
	create := set.String("create", "", "the table the migration creates")
	table := set.String("table", "", "the table the migration changes")
	dryRun := set.Bool("dry-run", false, "list the files without writing them")
	register := set.Bool("register", false, "also add the entry it prints to migrations.All")
	set.Usage = func() {
		writeUsage(e.stderr, makeMigrationUsage, set)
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
	m, err := scaffold.FindModule(dir)
	if err != nil {
		return failMake(e, "make:migration", err)
	}
	plan, err := scaffold.NewMigration(m, scaffold.MakeMigration{Name: rest[0], Dir: *into, Create: *create, Table: *table, Now: e.now()})
	if err != nil {
		return failMake(e, "make:migration", err)
	}
	return writePlan(e, "make:migration", plan, m.Root, *dryRun, *register)
}

// featureList is the values of origo new --with, a line for the features and one for the drivers.
func featureList() string {
	var features, drivers []string
	for _, f := range scaffold.Features {
		if strings.Contains(f, "/") {
			drivers = append(drivers, f)
		} else {
			features = append(features, f)
		}
	}
	return "  " + strings.Join(features, ", ") + "\n\nDrivers:\n  " + strings.Join(drivers, ", ") + "\n"
}
