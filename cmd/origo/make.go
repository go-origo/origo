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

const makeMigrationUsage = `usage: origo make:migration [flags] <name>

make:migration writes a migration named after the current UTC time and name,
such as database/migrations/2026_12_14_101500_create_posts_table.go, then prints
the entry to add to migrations.All. create_<table>_table creates the table,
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
	set.Usage = func() {
		_, _ = io.WriteString(e.stderr, makeMigrationUsage)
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
		return failMake(e, "make:migration", err)
	}
	plan, err := scaffold.NewMigration(m, scaffold.MakeMigration{Name: rest[0], Dir: *into, Create: *create, Table: *table, Now: e.now()})
	if err != nil {
		return failMake(e, "make:migration", err)
	}
	return writePlan(e, "make:migration", plan, m.Root, *dryRun)
}

const makeModelUsage = `usage: origo make:model [flags] <Name>

make:model writes a model, such as models/post.go for Post, with an ID and
timestamps, then prints the line that lists it in db.Config.Models. With
--migration it also writes the migration that creates its table, and with
--factory its factory; a collision in any file writes none.

Flags:
`

func makeModelCmd(dir string, args []string, e env) int {
	set := flag.NewFlagSet("origo make:model", flag.ContinueOnError)
	set.SetOutput(e.stderr)
	into := set.String("dir", "models", "the models package, relative to the module root")
	migration := set.Bool("migration", false, "also write the migration that creates its table")
	migrationDir := set.String("migration-dir", "database/migrations", "the migrations package")
	withFactory := set.Bool("factory", false, "also write its factory")
	factoryDir := set.String("factory-dir", "database/factories", "the factories package")
	dryRun := set.Bool("dry-run", false, "list the files without writing them")
	set.Usage = func() {
		_, _ = io.WriteString(e.stderr, makeModelUsage)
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
		return failMake(e, "make:model", err)
	}
	plan, err := scaffold.NewModel(m, scaffold.MakeModel{
		Name: rest[0], Dir: *into, Migration: *migration, MigrationDir: *migrationDir,
		Factory: *withFactory, FactoryDir: *factoryDir, Now: e.now(),
	})
	if err != nil {
		return failMake(e, "make:model", err)
	}
	return writePlan(e, "make:model", plan, m.Root, *dryRun)
}
