package main

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/go-origo/origo/internal/check"
	"github.com/go-origo/origo/internal/scaffold"
	"github.com/go-origo/origo/internal/term"
)

const devUsage = `usage: origo dev [flags] [-- app arguments]

dev builds the app, runs it, and rebuilds and restarts it whenever a file of
its module changes, as the system reports it (or, with --poll, as dev finds
every 300ms): Go files, go.mod, go.sum, .env files, and files an app
embeds (html, css, js, tmpl, sql, json, yaml, toml; --watch-ext adds others).
Hidden directories, those starting with _, node_modules, testdata, vendor and
those --exclude names are not watched. A build that fails
leaves the running app as it was. A restart interrupts the app, as Ctrl-C
does, and waits up to --grace for it to stop before killing it. After each
build the origo analyzer runs in the background and prints what it finds, and
with --client the TypeScript client is written again if it changed (see "origo
client:ts -h").

With --migrate, dev runs the app's pending migrations before each start. If one
fails, dev prints why, does not start the app and waits for a change. A migration
that make:migration wrote waits until it is filled in. One edited after it ran does
not run again: dev says so, and origo migrate:fresh rebuilds the database without
its data. Where migrate asks, as with APP_ENV=production, dev runs nothing.

The app runs without arguments, so it serves; give others after --.

Flags:
`

// listFlag is a flag of comma-separated values that can be repeated.
type listFlag []string

func (l *listFlag) String() string { return strings.Join(*l, ",") }

func (l *listFlag) Set(v string) error {
	*l = append(*l, split(v)...)
	return nil
}

// devHooks are what dev needs besides env, so tests can drive it.
type devHooks struct {
	// watch sends on changed after each change under root, until ctx ends.
	watch func(ctx context.Context, root string, changed chan<- struct{}) error
	spawn func(dir, bin string, args []string, e env) (process, error)
	// migrate runs the migrations of the app bin and returns the names of those applied.
	migrate func(ctx context.Context, dir, bin string, e env) ([]string, error)
	// pending returns the names of the migrations of the app bin that did not run.
	pending func(ctx context.Context, dir, bin string, e env) ([]string, error)
	analyze func(ctx context.Context, dir string) ([]check.Diagnostic, error)
	quiet   time.Duration // without changes before a build
}

// process is a running app.
type process interface {
	// Interrupt asks the app to stop, as Ctrl-C does.
	Interrupt()
	Kill()
	// Done is closed once the app has exited, with its status.
	Done() <-chan struct{}
	ExitCode() int
}

func defaultDevHooks() devHooks {
	return devHooks{
		spawn:   spawnApp,
		migrate: migrateApp,
		pending: pendingApp,
		analyze: func(ctx context.Context, dir string) ([]check.Diagnostic, error) {
			return check.Analyze(ctx, dir, "./...")
		},
		quiet: 200 * time.Millisecond,
	}
}

func devCmd(ctx context.Context, dir, pkg string, args []string, e env) int {
	set := flag.NewFlagSet("origo dev", flag.ContinueOnError)
	set.SetOutput(e.stderr)
	grace := set.Duration("grace", 10*time.Second, "how long a restart waits for the app to stop before killing it")
	noCheck := set.Bool("no-check", false, "do not run the analyzer after each build")
	migrate := set.Bool("migrate", false, "run the pending migrations before each start")
	var exts, exclude listFlag
	set.Var(&exts, "watch-ext", "also watch files with these comma-separated extensions, such as svg,png (repeatable)")
	client := set.String("client", "", "after each build, write the TypeScript client of client:ts to this `file`, such as web/src/api.ts")
	poll := set.Bool("poll", false, "look for changes every 300ms instead of being notified, for file systems that send no notifications such as some Docker volumes and NFS")
	set.Var(&exclude, "exclude", "do not watch these comma-separated directories: a name such as tmp anywhere, a path such as web/dist from the module root (repeatable)")
	set.Usage = func() {
		writeUsage(e.stderr, devUsage, set)
	}
	if probed(set, e) {
		return 0
	}
	if err := set.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	w, err := newWatchSet(exts, exclude)
	if err != nil {
		_, _ = fmt.Fprintf(e.stderr, "origo dev: %v\n", err)
		return 2
	}
	h := defaultDevHooks()
	if e.dev != nil {
		h = *e.dev
	}
	if h.watch == nil {
		h.watch = w.notify
		if *poll {
			h.watch = w.poll(300 * time.Millisecond)
		}
	}
	m, err := scaffold.FindModule(dir)
	if err != nil {
		_, _ = fmt.Fprintf(e.stderr, "origo dev: %v\n", err)
		return 1
	}
	// Ctrl-C reaches the app too, since it shares the terminal: dev then stops
	// it within grace and exits.
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()
	d := &devLoop{dir: dir, pkg: pkg, root: m.Root, args: set.Args(), e: e, h: h, grace: *grace, check: !*noCheck, migrate: *migrate,
		migrated: map[string]scaffold.MigrationFile{}}
	if *client != "" {
		d.client = joinDir(dir, *client)
	}
	return d.run(ctx)
}

type devLoop struct {
	dir, pkg, root string
	args           []string
	e              env
	h              devHooks
	grace          time.Duration
	check, migrate bool
	client         string // the file of the TypeScript client, or ""

	// migrated are the migrations dev ran, with what their files held then.
	migrated map[string]scaffold.MigrationFile

	app         process
	cleanup     func() // removes the running app's binary, when set
	stopCheck   context.CancelFunc
	stopRefresh context.CancelFunc
	clientMu    sync.Mutex // one write of the client at a time
	checks      sync.WaitGroup
	printMu     sync.Mutex
	lastPrinted string
}

func (d *devLoop) logf(format string, args ...any) {
	d.printMu.Lock()
	defer d.printMu.Unlock()
	s := styleFor(d.e.stderr)
	_, _ = fmt.Fprintf(d.e.stderr, "%s %s\n", s.bold(s.title, "origo dev:"), fmt.Sprintf(format, args...))
}

func (d *devLoop) run(ctx context.Context) int {
	defer d.stop()
	changed := make(chan struct{}, 1)
	watchCtx, stopWatch := context.WithCancel(ctx)
	defer stopWatch()
	d.checks.Go(func() {
		if err := d.h.watch(watchCtx, d.root, changed); err != nil && watchCtx.Err() == nil {
			d.logf("watching %s: %v", d.root, err)
			stopWatch()
		}
	})
	d.rebuild(ctx)
	for {
		var exited <-chan struct{}
		if d.app != nil {
			exited = d.app.Done()
		}
		select {
		case <-watchCtx.Done():
			if ctx.Err() == nil {
				return 1
			}
			return 0
		case <-exited:
			d.logf("the app exited with status %d; waiting for a change", d.app.ExitCode())
			d.app = nil
			d.dropBinary()
		case <-changed:
			// Wait until the files stop changing, so a save of many files or a
			// formatter's rewrite builds once.
			quiet := time.NewTimer(d.h.quiet)
		settle:
			for {
				select {
				case <-ctx.Done():
					quiet.Stop()
					return 0
				case <-changed:
					quiet.Reset(d.h.quiet)
				case <-quiet.C:
					break settle
				}
			}
			d.rebuild(ctx)
		}
	}
}

// rebuild builds the app and, if that works, replaces the running one.
func (d *devLoop) rebuild(ctx context.Context) {
	var files []scaffold.MigrationFile
	if d.migrate {
		files = scaffold.MigrationFiles(d.root) // before the build, so a later edit counts as one
	}
	bin, cleanup, err := d.e.build(ctx, d.dir, d.pkg, d.e.stderr)
	if err != nil {
		if ctx.Err() != nil {
			return
		}
		if d.app != nil {
			d.logf("build failed, the app keeps running: %v", err)
		} else {
			d.logf("build failed: %v", err)
		}
		return
	}
	d.stopApp()
	app, err := d.start(ctx, bin, files)
	if err != nil {
		if cleanup != nil {
			cleanup()
		}
		if ctx.Err() == nil {
			d.logf("%v", err)
		}
		return
	}
	d.app, d.cleanup = app, cleanup
	d.refresh(ctx, bin)
	if d.check {
		d.runCheck(ctx)
	}
}

// refresh reads the app's manifest in the background, for completion and the
// TypeScript client, so both follow the code the app runs. It cancels the previous
// run, which would write the client of older code.
func (d *devLoop) refresh(parent context.Context, bin string) {
	if d.e.cacheDir == nil && d.client == "" {
		return
	}
	if d.stopRefresh != nil {
		d.stopRefresh()
	}
	ctx, cancel := context.WithCancel(parent)
	d.stopRefresh = cancel
	d.checks.Go(func() {
		m, err := refreshManifest(ctx, d.dir, d.pkg, bin, d.e)
		d.clientMu.Lock()
		defer d.clientMu.Unlock()
		if d.client == "" || ctx.Err() != nil {
			return
		}
		changed := false
		if err == nil {
			changed, err = writeClient(d.client, m, false)
		}
		switch {
		case err != nil:
			d.logf("%s is not up to date: %v", d.client, err)
		case changed:
			d.logf("wrote %s", d.client)
		}
	})
}

// start runs bin, after its migrations if asked.
func (d *devLoop) start(ctx context.Context, bin string, files []scaffold.MigrationFile) (process, error) {
	if d.migrate {
		switch err := d.runMigrations(ctx, bin, files); {
		case errors.Is(err, errNoMigrate):
			d.logf("%v", err)
		case errors.Is(err, errMigrateAsks):
			return nil, err
		case err != nil:
			return nil, fmt.Errorf("the migrations failed (%w), so the app does not start; waiting for a change", err)
		}
	}
	return d.h.spawn(d.dir, bin, d.args, d.e)
}

// runMigrations runs the pending migrations of bin, unless one of files is still to be
// filled in: it would count as applied, and what is written in it later would never run.
func (d *devLoop) runMigrations(ctx context.Context, bin string, files []scaffold.MigrationFile) error {
	byName := map[string]scaffold.MigrationFile{}
	var empty []string
	for _, f := range files {
		byName[f.Name] = f
		if ran, ok := d.migrated[f.Name]; ok && ran.Sum != f.Sum {
			d.logf("%s changed after it ran, so the change is not in the database: origo migrate:fresh rebuilds it, without its data", f.Name)
			d.migrated[f.Name] = f
		}
		if f.Empty {
			empty = append(empty, f.Name)
		}
	}
	if len(empty) > 0 {
		pending, err := d.h.pending(ctx, d.dir, bin, d.e)
		if err != nil {
			return err
		}
		for _, name := range empty {
			if slices.Contains(pending, name) {
				d.logf("%s is empty, so no migration runs until you fill it in; origo migrate runs it as it is", name)
				return nil
			}
		}
	}
	applied, err := d.h.migrate(ctx, d.dir, bin, d.e)
	for _, name := range applied {
		d.logf("migrated %s", name)
		d.migrated[name] = byName[name]
	}
	return err
}

// runCheck runs the analyzer in the background, canceling the previous run.
func (d *devLoop) runCheck(parent context.Context) {
	if d.stopCheck != nil {
		d.stopCheck()
	}
	ctx, cancel := context.WithCancel(parent)
	d.stopCheck = cancel
	d.checks.Go(func() {
		diags, err := d.h.analyze(ctx, d.root)
		if ctx.Err() != nil {
			return
		}
		s := styleFor(d.e.stderr)
		prefix := s.bold(s.title, "origo check:")
		var b strings.Builder
		if err != nil {
			fmt.Fprintf(&b, "%s %v\n", prefix, err)
		}
		for _, diag := range diags {
			if s.on {
				fmt.Fprintf(&b, "%s %s %s\n", prefix, s.paint(s.muted, term.Sanitize(fmt.Sprintf("%s:%d:", diag.File, diag.Line))), term.Sanitize(diag.Message))
			} else {
				fmt.Fprintf(&b, "%s %s\n", prefix, diag)
			}
		}
		d.printMu.Lock()
		defer d.printMu.Unlock()
		// The same findings after every save would drown the app's output.
		if b.String() != d.lastPrinted {
			d.lastPrinted = b.String()
			if b.Len() == 0 {
				b.WriteString(prefix + " " + s.paint(s.ok, "no findings") + "\n")
			}
			_, _ = io.WriteString(d.e.stderr, b.String())
		}
	})
}

// stopApp interrupts the running app and waits for it, killing it after grace.
func (d *devLoop) stopApp() {
	if d.app == nil {
		return
	}
	d.app.Interrupt()
	select {
	case <-d.app.Done():
	case <-time.After(d.grace):
		d.logf("the app did not stop within %s: killing it", d.grace)
		d.app.Kill()
		<-d.app.Done()
	}
	d.app = nil
	d.dropBinary()
}

func (d *devLoop) dropBinary() {
	if d.cleanup != nil {
		d.cleanup()
		d.cleanup = nil
	}
}

func (d *devLoop) stop() {
	if d.stopCheck != nil {
		d.stopCheck()
	}
	if d.stopRefresh != nil {
		d.stopRefresh()
	}
	d.stopApp()
	d.checks.Wait()
}

// childProcess is an app started with os/exec.
type childProcess struct {
	cmd  *exec.Cmd
	done chan struct{}
	code int
}

var (
	errNoMigrate   = errors.New("the app has no migrate command, so --migrate does nothing: origo add sqlite adds a database")
	errMigrateAsks = errors.New("the app does not start: origo migrate asks before it writes to this database, since APP_ENV is production or not set. Run it yourself, and origo dev without --migrate; waiting for a change")
)

// migrateApp runs "bin migrate". It does not answer when the command asks to confirm.
func migrateApp(ctx context.Context, dir, bin string, e env) ([]string, error) {
	var result struct {
		Applied []struct {
			Name string `json:"name"`
		} `json:"applied"`
	}
	if err := appJSON(ctx, dir, bin, "migrate", &result, e); err != nil {
		return nil, err
	}
	names := make([]string, len(result.Applied))
	for i, m := range result.Applied {
		names[i] = m.Name
	}
	return names, nil
}

func pendingApp(ctx context.Context, dir, bin string, e env) ([]string, error) {
	var result struct {
		Migrations []struct {
			Name   string `json:"name"`
			Status string `json:"status"`
		} `json:"migrations"`
	}
	if err := appJSON(ctx, dir, bin, "migrate:status", &result, e); err != nil {
		return nil, err
	}
	var names []string
	for _, m := range result.Migrations {
		if m.Status == "pending" {
			names = append(names, m.Name)
		}
	}
	return names, nil
}

// appJSON runs a command of origo/database/migrate and reads its output. The command
// prints its errors itself. An interrupt lets the migration that runs roll back.
func appJSON(ctx context.Context, dir, bin, command string, result any, e env) error {
	var out, errOut bytes.Buffer
	cmd := exec.CommandContext(ctx, bin, command) //nolint:gosec // G204: runs the app binary origo just built
	cmd.Dir, cmd.Stdout, cmd.Stderr = dir, &out, &errOut
	cmd.Cancel = func() error {
		if runtime.GOOS == "windows" {
			return cmd.Process.Kill()
		}
		return cmd.Process.Signal(os.Interrupt)
	}
	cmd.WaitDelay = 10 * time.Second
	err := cmd.Run()
	if err != nil {
		switch msg := errOut.String(); {
		case strings.Contains(msg, "unknown command: "+command):
			return errNoMigrate
		case strings.Contains(msg, "[y/N]") && strings.Contains(msg, "command aborted"):
			return errMigrateAsks
		}
		_, _ = e.stderr.Write(out.Bytes())
	}
	_, _ = e.stderr.Write(errOut.Bytes())
	if err != nil {
		return err
	}
	if err := json.Unmarshal(out.Bytes(), result); err != nil {
		return fmt.Errorf("the app's %s command is not that of origo/database/migrate: %w", command, err)
	}
	return nil
}

func spawnApp(dir, bin string, args []string, e env) (process, error) {
	cmd := exec.Command(bin, args...) //nolint:gosec,noctx // G204: runs the app binary origo just built; it stops through Interrupt, not a context
	cmd.Dir = dir
	cmd.Stdin, cmd.Stdout, cmd.Stderr = e.stdin, e.stdout, e.stderr
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	p := &childProcess{cmd: cmd, done: make(chan struct{})}
	go func() {
		_ = cmd.Wait()
		p.code = cmd.ProcessState.ExitCode()
		close(p.done)
	}()
	return p, nil
}

func (p *childProcess) Interrupt() {
	if runtime.GOOS == "windows" { // no interrupt to send to another process
		p.Kill()
		return
	}
	_ = p.cmd.Process.Signal(os.Interrupt)
}

func (p *childProcess) Kill()                 { _ = p.cmd.Process.Kill() }
func (p *childProcess) Done() <-chan struct{} { return p.done }
func (p *childProcess) ExitCode() int         { return p.code }
