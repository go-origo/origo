package origo

import (
	"cmp"
	"context"
	"encoding/json/v2"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"runtime"
	"slices"
	"strings"
	"text/tabwriter"

	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/channel"
	"github.com/go-origo/origo/internal/manifest"
	"github.com/go-origo/origo/internal/term"
)

// builtins are the commands every app answers before its own, even without a CLI
// channel. A CLI command whose first word is one of them fails New and Run.
var builtins = []string{"about", "command:call", "deploy:check", "env:check", "event:list", "manifest:dump", "openapi:dump", "proto:dump", "route:list", "route:show", "schedule:clear-cache", "schedule:list", "schedule:run"}

// Builtin answers the inspection commands every app has, for a main that calls New
// instead of Run:
//
//	if ok, code := origo.Builtin(opts, os.Args[1:], os.Stdout, os.Stderr); ok {
//		os.Exit(code)
//	}
//
// It reports false when args name another command, and otherwise the exit status.
// The commands are:
//
//	route:list    [--channel=http|cli|mcp|ws|cron|grpc|queue] [--json]
//	route:show    <command> [--channel=...] [--json]
//	manifest:dump [-o file]
//	about         [--json]
//	command:call  <command> [--json '{...}' | --json @file | --json -] [--pretty] [--yes]
//	env:check     [--example=.env.example] [--json]
//	deploy:check  [--env-file=file] [--strict] [--json]
//	event:list    [--json]
//	openapi:dump  [-o file]
//	proto:dump    [-o dir] [--force]
//	schedule:list [--json]
//	schedule:clear-cache [job]
//	schedule:run  <job>
//
// Inspecting runs project code: like New it reads the environment, runs Configure,
// starts the registered modules, registers the routes and runs the OnBuild hooks. It
// never serves a request, and it stops the modules before it returns.
//
// command:call runs one command now, as Call does from Go (Before hooks,
// middleware, resolvers and the Call view's validation), with the modules
// started, and prints its result as JSON, or each item of a stream as a line
// of JSON: the result alone, without the headers, cookies or status of its
// output. Like schedule:run, it runs the app's own code, and it exits with the
// status of the command's error. A command with cli.Confirm or a CLIConfirm
// input asks on a terminal first, or needs --yes. The Call view has no header,
// cookie or flag, so a resolver that reads one (such as authentication from a
// token) sees none, as from a Call in Go.
//
// deploy:check stops after Configure too, and reports what the configuration
// lacks for production, never quoting a value: errors for what env:check finds,
// and warnings (which fail it only with --strict) for an APP_ENV other than
// production, no APP_VERSION, no APP_URL, an APP_URL or APP_FRONTEND_URL that is
// localhost or not https, variables read from .env, CLI_YES, HTTP on loopback only,
// no health route, the docs UI, no CrossOrigin protection, disabled timeouts, MCP and WebSocket
// that accept only loopback hosts, MCP without RequireInitialize, and each
// module's Deploy messages.
//
// openapi:dump writes the HTTP channel's OpenAPI document. proto:dump writes the
// proto3 files of the gRPC channel (or of any channel that exports files): the
// only one to stdout, or every one under -o, never overwriting one without
// --force.
//
// schedule:list shows the cron jobs with their next run; an @every job has none
// until the scheduler starts. It marks a job [locked] while its
// cron.WithoutOverlapping lock is held, and warns when cron.OnOneRunner or
// cron.WithoutOverlapping lock on the memory cache. schedule:clear-cache releases the
// WithoutOverlapping lock of one job, or of all of them, for a run that hangs: run it only
// then, as it also releases the locks of jobs that still run. schedule:run runs one job now,
// through the cron channel as the scheduler would, with the modules started: it is
// the only built-in that runs the app's own code, and it exits with the job's status.
//
// env:check stops earlier, after Configure: it starts no module, so it reports every
// missing or invalid variable the configuration reads (with its source but never its
// value) even when the app cannot start, and compares them with .env.example. It
// exits with status 1 when a required variable is missing, a value that Env or a
// built-in channel setting reads is invalid, the configuration fails, or a module's
// Validate rejects its configuration, such as a pool size of 0. A value that only a
// module's Start checks is not checked.
func Builtin[S any, P interface {
	*S
	Build() error
}](o Options[S], args []string, stdout, stderr io.Writer) (handled bool, code int) {
	if len(args) == 0 {
		return false, 0
	}
	var err error
	switch args[0] {
	case "env:check":
		err = envCheck(o, args[1:], stdout)
	case "command:call":
		err = commandCall[S, P](o, args[1:], stdout, stderr)
	case "deploy:check":
		err = deployCheck(o, args[1:], stdout)
	case "openapi:dump":
		err = openapiDump[S, P](o, args[1:], stdout)
	case "proto:dump":
		err = protoDump[S, P](o, args[1:], stdout)
	case "schedule:list":
		err = scheduleList[S, P](o, args[1:], stdout, stderr)
	case "schedule:clear-cache":
		err = scheduleClearCache[S, P](o, args[1:], stdout)
	case "schedule:run":
		err = scheduleRun[S, P](o, args[1:], stdout)
	case "about":
		err = about(args[1:], stdout, func() (m *manifest.Manifest, mods []moduleAbout, err error) {
			err = withAppCloser[S, P](o, func(_ *S, _ *core.Built, got *manifest.Manifest, c *closer) error {
				m = got
				for _, describe := range c.modules {
					mods = append(mods, describe())
				}
				return nil
			})
			return m, mods, err
		})
	default:
		run := map[string]func([]string, io.Writer, func() (*manifest.Manifest, error)) error{
			"event:list":    eventList,
			"manifest:dump": dumpManifest,
			"route:list":    routeList,
			"route:show":    routeShow,
		}[args[0]]
		if run == nil {
			return false, 0
		}
		err = run(args[1:], stdout, func() (*manifest.Manifest, error) { return inspect[S, P](o) })
	}
	switch {
	case err == nil, errors.Is(err, flag.ErrHelp):
		return true, 0
	case errors.Is(err, errUsage):
		_, _ = fmt.Fprintf(stderr, "error: %s %v\n", args[0], err)
		return true, 2
	default:
		// A command's error may carry stored data: never let it drive the terminal.
		_, _ = fmt.Fprintln(stderr, "error:", term.Sanitize(err.Error()))
		return true, core.ExitCode(err)
	}
}

var errUsage = errors.New("usage")

func usage(format string, args ...any) error {
	return fmt.Errorf("%w: %s", errUsage, fmt.Sprintf(format, args...))
}

// inspect creates the app as New does, describes it and stops its modules.
func inspect[S any, P interface {
	*S
	Build() error
}](o Options[S]) (m *manifest.Manifest, err error) {
	err = withApp[S, P](o, func(_ *S, _ *core.Built, got *manifest.Manifest) error {
		m = got
		return nil
	})
	return m, err
}

// withApp creates the app as New does, calls f with it, its built state and its
// manifest, and stops its modules.
func withApp[S any, P interface {
	*S
	Build() error
}](o Options[S], f func(a *S, built *core.Built, m *manifest.Manifest) error) error {
	return withAppCloser[S, P](o, func(a *S, built *core.Built, m *manifest.Manifest, _ *closer) error {
		return f(a, built, m)
	})
}

// withAppCloser is withApp that also passes the app's closer, which holds what
// the app values do not show through an app type: the started modules as about
// shows them and the clock.
func withAppCloser[S any, P interface {
	*S
	Build() error
}](o Options[S], f func(a *S, built *core.Built, m *manifest.Manifest, c *closer) error) (err error) {
	a, c, err := create[S, P](o)
	if err != nil {
		return err
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), closeTimeout)
		defer cancel()
		err = errors.Join(err, c.close(ctx))
	}()
	built, err := builtApp(a)
	if err != nil {
		return err
	}
	var modules []string
	for _, m := range registered() {
		modules = append(modules, m.name())
	}
	return f(a, built, manifest.Build(manifest.Source{
		App:     manifest.App{Name: c.app.Name, Version: c.app.Version},
		Modules: modules,
		Mounts:  c.mounts,
		Built:   built,
	}), c)
}

// builtApp reaches Core.BuiltApp, which an app type hides when it declares or
// embeds another BuiltApp.
func builtApp(a any) (*core.Built, error) {
	app, ok := a.(interface {
		BuiltApp(channel.Key) (*core.Built, error)
	})
	if !ok {
		return nil, fmt.Errorf("origo: %T hides core.Core's BuiltApp method: rename its own", a)
	}
	return app.BuiltApp(channel.Key{})
}

// reserved fails for each CLI command whose first word is a built-in command.
func reserved(a any) error {
	built, err := builtApp(a)
	if err != nil {
		return err
	}
	var errs []error
	for _, info := range built.Commands {
		word, _, _ := strings.Cut(info.Address("cli"), " ")
		if slices.Contains(builtins, word) {
			errs = append(errs, fmt.Errorf("%s: the CLI command %q is reserved by origo: rename it", info.At, word))
		}
	}
	return errors.Join(errs...)
}

func flags(name string) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	return fs
}

// parse reads flags placed before and after the positional arguments. For --help
// it prints the flags to w.
func parse(fs *flag.FlagSet, args []string, w io.Writer) ([]string, error) {
	var pos []string
	for {
		if err := fs.Parse(args); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				_, _ = fmt.Fprintf(w, "usage: %s [flags]\n", fs.Name())
				fs.SetOutput(w)
				fs.PrintDefaults()
				return nil, err
			}
			return nil, usage("%v", err)
		}
		args = fs.Args()
		if len(args) == 0 {
			return pos, nil
		}
		pos = append(pos, args[0])
		args = args[1:]
	}
}

func channelFlag(fs *flag.FlagSet) *string {
	return fs.String("channel", "", "show only this channel: http, cli, mcp, ws, cron, grpc or queue")
}

func checkChannel(ch string) error {
	if ch != "" && !manifest.KnownChannel(ch) {
		return usage("unknown channel %q: use http, cli, mcp, ws, cron, grpc or queue", ch)
	}
	return nil
}

func routeList(args []string, w io.Writer, load func() (*manifest.Manifest, error)) error {
	fs := flags("route:list")
	ch, asJSON := channelFlag(fs), fs.Bool("json", false, "print JSON")
	pos, err := parse(fs, args, w)
	if err != nil {
		return err
	}
	if len(pos) > 0 {
		return usage("takes no arguments, got %q", pos[0])
	}
	if err := checkChannel(*ch); err != nil {
		return err
	}
	m, err := load()
	if err != nil {
		return err
	}
	m = m.Filter(*ch)
	if *asJSON {
		return m.Encode(w)
	}
	return manifest.WriteList(w, m)
}

func routeShow(args []string, w io.Writer, load func() (*manifest.Manifest, error)) error {
	fs := flags("route:show")
	ch, asJSON := channelFlag(fs), fs.Bool("json", false, "print JSON")
	pos, err := parse(fs, args, w)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return usage("takes one command, such as todos.Service.Create, \"POST /todos\" or \"todo create\"")
	}
	if err := checkChannel(*ch); err != nil {
		return err
	}
	m, err := load()
	if err != nil {
		return err
	}
	c, err := findCommand(m, pos[0])
	if err != nil {
		return err
	}
	if *ch != "" {
		bound := m.Filter(*ch).Find(c.ID)
		if len(bound) != 1 || bound[0].ID != c.ID {
			return core.ChannelError(channel.Key{}, core.CategoryNotFound, "not_bound", fmt.Sprintf("%s is not bound to %s", manifest.ShortID(c), *ch))
		}
		c = bound[0]
	}
	if *asJSON {
		return m.EncodeCommand(w, c)
	}
	return manifest.WriteShow(w, m, c, *ch)
}

func dumpManifest(args []string, w io.Writer, load func() (*manifest.Manifest, error)) error {
	fs := flags("manifest:dump")
	out := fs.String("o", "", "write to this file instead of stdout")
	pos, err := parse(fs, args, w)
	if err != nil {
		return err
	}
	if len(pos) > 0 {
		return usage("takes no arguments, got %q", pos[0])
	}
	m, err := load()
	if err != nil {
		return err
	}
	if *out == "" {
		return m.Encode(w)
	}
	f, err := os.Create(*out)
	if err != nil {
		return err
	}
	return errors.Join(m.Encode(f), f.Close())
}

func about(args []string, w io.Writer, load func() (*manifest.Manifest, []moduleAbout, error)) error {
	fs := flags("about")
	asJSON := fs.Bool("json", false, "print JSON")
	pos, err := parse(fs, args, w)
	if err != nil {
		return err
	}
	if len(pos) > 0 {
		return usage("takes no arguments, got %q", pos[0])
	}
	m, mods, err := load()
	if err != nil {
		return err
	}
	mods = slices.SortedFunc(slices.Values(mods), func(a, b moduleAbout) int { return cmp.Compare(a.Name, b.Name) })
	if mods == nil {
		mods = []moduleAbout{}
	}
	info := struct {
		App      manifest.App `json:"app"`
		Origo    string       `json:"origo"`
		Go       string       `json:"go"`
		Channels []string     `json:"channels"`
		Modules  []string     `json:"modules"`
		// ModuleInfo has each started module with what its Describe says.
		ModuleInfo []moduleAbout `json:"moduleInfo"`
		Commands   int           `json:"commands"`
		Events     int           `json:"events"`
	}{m.App, m.Origo, runtime.Version(), m.Channels, m.Modules, mods, len(m.Commands), len(m.Events)}
	if *asJSON {
		b, err := channel.MarshalJSON(info)
		if err != nil {
			return err
		}
		_, err = fmt.Fprintf(w, "%s\n", b)
		return err
	}
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	// The app's name and version come from the environment: never let them drive the terminal.
	_, _ = fmt.Fprintf(tw, "Application\t%s\n", term.Sanitize(strings.TrimSpace(cmp.Or(m.App.Name, "-")+" "+m.App.Version)))
	_, _ = fmt.Fprintf(tw, "Origo\t%s\n", term.Sanitize(m.Origo))
	_, _ = fmt.Fprintf(tw, "Go\t%s\n", info.Go)
	_, _ = fmt.Fprintf(tw, "Channels\t%s\n", term.Sanitize(cmp.Or(strings.Join(m.Channels, ", "), "-")))
	var names []string
	for _, mod := range mods {
		if mod.About != "" {
			names = append(names, mod.Name+" ("+mod.About+")")
		} else {
			names = append(names, mod.Name)
		}
	}
	// A module's description can carry a host from the environment: sanitize it.
	_, _ = fmt.Fprintf(tw, "Modules\t%s\n", term.Sanitize(cmp.Or(strings.Join(names, ", "), "-")))
	_, _ = fmt.Fprintf(tw, "Commands\t%d\n", info.Commands)
	_, _ = fmt.Fprintf(tw, "Events\t%d\n", info.Events)
	return tw.Flush()
}

func eventList(args []string, w io.Writer, load func() (*manifest.Manifest, error)) error {
	fs := flags("event:list")
	asJSON := fs.Bool("json", false, "print JSON")
	pos, err := parse(fs, args, w)
	if err != nil {
		return err
	}
	if len(pos) > 0 {
		return usage("takes no arguments, got %q", pos[0])
	}
	m, err := load()
	if err != nil {
		return err
	}
	if *asJSON {
		b, err := channel.MarshalJSON(struct {
			Events []*manifest.Event `json:"events"`
		}{m.Events}, json.Deterministic(true))
		if err != nil {
			return err
		}
		_, err = fmt.Fprintf(w, "%s\n", b)
		return err
	}
	return manifest.WriteEvents(w, m)
}
