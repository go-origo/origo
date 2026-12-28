package main

import (
	"context"
	"flag"
	"fmt"
	"strings"

	"github.com/go-origo/origo/internal/scaffold"
)

const makeCommandUsage = `usage: origo make:command [flags] <package>.<Name>

make:command writes a command and its parity test in the package directory,
relative to the module root (todos.Complete writes todos/complete.go and
todos/complete_test.go), then prints the line that registers it in
routes.Register; --register adds that line, and the import, to
routes/routes.go instead. If routes.Register has the group origo new writes,
api := a.HTTP("/api").Branch(), a command bound to HTTP goes on api; the group
is not recognised in another form. It never overwrites a file, nor reuses a
name the package declares.

Flags:
`

func makeCommandCmd(dir string, args []string, e env) int {
	set := flag.NewFlagSet("origo make:command", flag.ContinueOnError)
	set.SetOutput(e.stderr)
	with := set.String("with", "", "the channels to bind it to, some of "+strings.Join(scaffold.CommandChannels, ",")+" (default: those of "+strings.Join(scaffold.DefaultChannels, ",")+" the app has, without cli in one with auth)")
	summary := set.String("summary", "", `what it does, completing "<Name> ...", such as "marks a todo as done"`)
	dryRun := set.Bool("dry-run", false, "list the files without writing them")
	register := set.Bool("register", false, "also add the registration it prints to the app's files, such as routes.Register")
	set.Usage = func() {
		writeUsage(e.stderr, makeCommandUsage, set)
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
		return failMake(e, "make:command", err)
	}
	plan, err := scaffold.NewCommand(m, scaffold.MakeCommand{Ref: rest[0], With: split(*with), Summary: *summary})
	if err != nil {
		return failMake(e, "make:command", err)
	}
	return writePlan(e, "make:command", plan, m.Root, *dryRun, *register)
}

// writePlan writes plan under root, or only lists it with dryRun, then prints
// what comes next. With register it also adds the registrations to the app's
// files, and prints only what remains to do.
func writePlan(e env, cmd string, plan *scaffold.Plan, root string, dryRun, register bool) int {
	next := plan.Next
	if register {
		if err := plan.Register(root); err != nil {
			return failMake(e, cmd, err)
		}
		next = plan.After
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
	register := set.Bool("register", false, "also add the registration it prints to the app's files, such as routes.Register")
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

const makeModelUsage = `usage: origo make:model [flags] <Name>

make:model writes a model, such as models/post.go for Post, with an ID and
timestamps, then prints the line that lists it in db.Config.Models. With
--migration it also writes the migration that creates its table, and with
--factory its factory; a collision in any file writes none. --register adds
the printed lines to c.Models in bootstrap and to migrations.All instead.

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
	register := set.Bool("register", false, "also add the registration it prints to the app's files, such as routes.Register")
	set.Usage = func() {
		writeUsage(e.stderr, makeModelUsage, set)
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
		return failMake(e, "make:model", err)
	}
	plan, err := scaffold.NewModel(m, scaffold.MakeModel{
		Name: rest[0], Dir: *into, Migration: *migration, MigrationDir: *migrationDir,
		Factory: *withFactory, FactoryDir: *factoryDir, Now: e.now(),
	})
	if err != nil {
		return failMake(e, "make:model", err)
	}
	return writePlan(e, "make:model", plan, m.Root, *dryRun, *register)
}

// makeRefCmd runs a generator that takes one <package>.<Name> argument.
func makeRefCmd(dir string, args []string, e env, name, usage string, flags func(*flag.FlagSet) func(m scaffold.Module, ref string) (*scaffold.Plan, error)) int {
	set := flag.NewFlagSet("origo "+name, flag.ContinueOnError)
	set.SetOutput(e.stderr)
	plan := flags(set)
	dryRun := set.Bool("dry-run", false, "list the files without writing them")
	set.Usage = func() {
		writeUsage(e.stderr, usage, set)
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
		return failMake(e, name, err)
	}
	p, err := plan(m, rest[0])
	if err != nil {
		return failMake(e, name, err)
	}
	return writePlan(e, name, p, m.Root, *dryRun, false)
}

const makeEventUsage = `usage: origo make:event [flags] <package>.<Name>

make:event writes a typed domain event, its payload type and a test that
dispatches it to a listener (todos.Completed writes todos/completed.go and
todos/completed_test.go), then prints how to dispatch it, listen to it and
broadcast it. It never overwrites a file, nor reuses a name the package
declares.

Flags:
`

func makeEventCmd(dir string, args []string, e env) int {
	return makeRefCmd(dir, args, e, "make:event", makeEventUsage, func(set *flag.FlagSet) func(scaffold.Module, string) (*scaffold.Plan, error) {
		keyed := set.Bool("keyed", false, "a KeyedEvent, dispatched and subscribed per key, such as a todo's id")
		summary := set.String("summary", "", `when it is dispatched, completing "dispatched when ...", such as "a todo is completed"`)
		return func(m scaffold.Module, ref string) (*scaffold.Plan, error) {
			return scaffold.NewEvent(m, scaffold.MakeEvent{Ref: ref, Keyed: *keyed, Summary: *summary})
		}
	})
}

const makeMiddlewareUsage = `usage: origo make:middleware [flags] <package>.<Name>

make:middleware writes middleware and a test that runs a command behind it
(auth.RequireAdmin writes auth/require_admin.go and its test), then prints
how to attach it. It never overwrites a file, nor reuses a name the package
declares.

Flags:
`

func makeMiddlewareCmd(dir string, args []string, e env) int {
	return makeRefCmd(dir, args, e, "make:middleware", makeMiddlewareUsage, func(set *flag.FlagSet) func(scaffold.Module, string) (*scaffold.Plan, error) {
		summary := set.String("summary", "", `what it does, completing "middleware that ...", such as "requires an admin"`)
		return func(m scaffold.Module, ref string) (*scaffold.Plan, error) {
			return scaffold.NewMiddleware(m, scaffold.MakeMiddleware{Ref: ref, Summary: *summary})
		}
	})
}

const makeJobUsage = `usage: origo make:job [flags] <package>.<Name>

make:job writes a command without input that runs on a schedule, and a test
that runs it once (todos.PurgeExpired writes todos/purge_expired.go and its
test), then prints its cron registration. It never overwrites a file, nor
reuses a name the package declares.

Flags:
`

func makeJobCmd(dir string, args []string, e env) int {
	return makeRefCmd(dir, args, e, "make:job", makeJobUsage, func(set *flag.FlagSet) func(scaffold.Module, string) (*scaffold.Plan, error) {
		schedule := set.String("schedule", "@every 1h", `when it runs: 5 cron fields, such as "0 3 * * *", or @every 15m, @daily, ...`)
		summary := set.String("summary", "", `what it does, such as "deletes the expired todos"`)
		return func(m scaffold.Module, ref string) (*scaffold.Plan, error) {
			return scaffold.NewJob(m, scaffold.MakeJob{Ref: ref, Schedule: *schedule, Summary: *summary})
		}
	})
}

const makeModuleUsage = `usage: origo make:module [flags] <package dir>

make:module writes a package that registers an origo module, with its Config,
its environment variables, Start, Stop, Deploy and From, and a test that
starts it (payments writes payments/payments.go and its test; the last
element of the directory names the module and the PAYMENTS_* variables), then
prints how to import and configure it. The directory must hold no package yet.

Flags:
`

func makeModuleCmd(dir string, args []string, e env) int {
	return makeRefCmd(dir, args, e, "make:module", makeModuleUsage, func(*flag.FlagSet) func(scaffold.Module, string) (*scaffold.Plan, error) {
		return func(m scaffold.Module, d string) (*scaffold.Plan, error) {
			return scaffold.NewModule(m, scaffold.MakeModule{Dir: d})
		}
	})
}

const makeResourceUsage = `usage: origo make:resource [flags] <Name>

make:resource writes the model Name with its migration and factory (as
--with asks), and a package of commands that create, read, list, change and
delete its records (Post writes posts/posts.go), with a test that runs them
against DATABASE_URL in a schema, or SQLite file, of its own; without DATABASE_URL, in
memory in an app with the SQLite driver. It then prints their
registration, bound only to the channels --channels selects; --register adds
it, with the model and the migration, to routes, bootstrap and migrations.All
instead. In an app with auth each record belongs to the user who creates it,
and the commands find no other; --shared writes them for records that every
logged-in user reads and changes. It works in an app that "origo new
--with=db" or "--with=sqlite" created, and never overwrites a file.

Flags:
`

func makeResourceCmd(dir string, args []string, e env) int {
	set := flag.NewFlagSet("origo make:resource", flag.ContinueOnError)
	set.SetOutput(e.stderr)
	with := set.String("with", strings.Join(scaffold.ResourceParts, ","), "what to generate besides the commands, some of "+strings.Join(scaffold.ResourceParts, ",")+"; without model, models.<Name> must exist")
	channels := set.String("channels", "", "the channels the printed registration binds, some of "+strings.Join(scaffold.ResourceChannels, ","))
	dryRun := set.Bool("dry-run", false, "list the files without writing them")
	register := set.Bool("register", false, "also add the registration it prints to the app's files, such as routes.Register")
	shared := set.Bool("shared", false, "in an app with auth, let every logged-in user read and change every record")
	set.Usage = func() {
		writeUsage(e.stderr, makeResourceUsage, set)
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
		return failMake(e, "make:resource", err)
	}
	w := split(*with)
	if w == nil {
		w = []string{}
	}
	p, err := scaffold.NewResource(m, scaffold.MakeResource{Name: rest[0], With: w, Channels: split(*channels), Shared: *shared, Now: e.now()})
	if err != nil {
		return failMake(e, "make:resource", err)
	}
	return writePlan(e, "make:resource", p, m.Root, *dryRun, *register)
}

const makeTestUsage = `usage: origo make:test [flags] <package>.<Name>

make:test writes a parity test for a command or stream command the package
already declares (todos.Complete writes todos/complete_test.go): it binds the
command to the channels --channels selects, which origotest drives besides
Call, and fails if one answers differently. It never overwrites a file, nor
reuses a name the package declares.

Flags:
`

func makeTestCmd(dir string, args []string, e env) int {
	return makeRefCmd(dir, args, e, "make:test", makeTestUsage, func(set *flag.FlagSet) func(scaffold.Module, string) (*scaffold.Plan, error) {
		channels := set.String("channels", strings.Join(scaffold.TestChannels, ","), "the channels the test binds it to besides Call, some of "+strings.Join(scaffold.TestChannels, ","))
		return func(m scaffold.Module, ref string) (*scaffold.Plan, error) {
			ch := split(*channels)
			if ch == nil {
				ch = []string{}
			}
			return scaffold.NewTest(m, scaffold.MakeTest{Ref: ref, Channels: ch})
		}
	})
}

const addUsage = `usage: origo add [flags] <feature>...

add adds features and drivers to an app laid out by origo new, such as

  origo add auth
  origo add mail/resend session/redis drive/s3

It adds what they need too, writes the files the app lacks, edits app, bootstrap,
config, routes and migrations.All, documents their variables in .env.example, sets
them in .env with generated keys, and runs go get and go mod tidy. What the app
already has is skipped, so running it twice changes nothing. An edit for which it does
not find the place, in an app that differs from what origo new writes, is not made: it
does the rest, prints the lines to add by hand and exits with status 1.

Features:
`

func addCmd(ctx context.Context, dir string, args []string, e env) int {
	set := flag.NewFlagSet("origo add", flag.ContinueOnError)
	set.SetOutput(e.stderr)
	dryRun := set.Bool("dry-run", false, "print the files, changes and go commands without writing or running them")
	noInstall := set.Bool("no-install", false, "print the go commands instead of running them")
	set.Usage = func() {
		writeUsage(e.stderr, addUsage+featureList()+"\nFlags:\n", set)
	}
	if probed(set, e) {
		return 0
	}
	rest, code := parseFlags(set, args)
	if code >= 0 {
		return code
	}
	if len(rest) == 0 {
		set.Usage()
		return 2
	}
	m, err := scaffold.FindModule(dir)
	if err != nil {
		return failMake(e, "add", err)
	}
	plan, err := scaffold.NewAdd(m, rest, e.now())
	if err != nil {
		return failMake(e, "add", err)
	}
	if err := plan.Check(m.Root); err != nil {
		return failMake(e, "add", err)
	}
	if !*dryRun {
		if err := plan.Write(m.Root); err != nil {
			return failMake(e, "add", err)
		}
	}
	printPlan(e.stdout, plan)
	s := styleFor(e.stdout)
	commands := goCommands(plan.Run)
	switch {
	case commands == "":
	case *dryRun:
		for line := range strings.Lines(commands) {
			_, _ = fmt.Fprint(e.stdout, "run ", line)
		}
	case *noInstall:
		_, _ = fmt.Fprintf(e.stdout, "\n%s\n%s", s.bold("", "Next:"), s.next(indent(commands)))
	default:
		if left := e.install(ctx, "add", m.Root, plan); left != nil {
			_, _ = fmt.Fprintf(e.stdout, "\n%s\n%s", s.bold("", "Next:"), s.next(indent(goCommands(left))))
			code = 1
		}
	}
	if !*dryRun && plan.Next != "" {
		_, _ = fmt.Fprintf(e.stdout, "\n%s", s.next(plan.Next))
	}
	for _, text := range plan.Manual {
		_, _ = fmt.Fprintf(e.stdout, "\n%s %s", s.bold(s.required, "By hand:"), text)
	}
	if len(plan.Manual) > 0 {
		_, _ = fmt.Fprintf(e.stderr, "origo add: %d left to do by hand\n", len(plan.Manual))
		code = 1
	}
	return max(code, 0)
}

// featureList is the values of origo add, a line for the features and one for the drivers.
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
