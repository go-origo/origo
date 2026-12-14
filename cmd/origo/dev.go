package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"os/signal"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/go-origo/origo/internal/check"
	"github.com/go-origo/origo/internal/scaffold"
)

const devUsage = `usage: origo dev [flags] [-- app arguments]

dev builds the app, runs it, and rebuilds and restarts it whenever a file of
its module changes: Go files, go.mod, go.sum, .env files, and files an app
embeds (html, css, js, tmpl, sql, json, yaml, toml; --watch-ext adds others).
Hidden directories, those starting with _, node_modules, testdata, vendor and
those --exclude names are not watched. A build that fails
leaves the running app as it was. A restart interrupts the app, as Ctrl-C
does, and waits up to --grace for it to stop before killing it. After each
build the origo analyzer runs in the background and prints what it finds.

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
	scan     func(root string) (string, error)
	spawn    func(dir, bin string, args []string, e env) (process, error)
	analyze  func(ctx context.Context, dir string) ([]check.Diagnostic, error)
	interval time.Duration // between scans
	quiet    time.Duration // without changes before a build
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
		spawn: spawnApp,
		analyze: func(ctx context.Context, dir string) ([]check.Diagnostic, error) {
			return check.Analyze(ctx, dir, "./...")
		},
		interval: 300 * time.Millisecond, quiet: 200 * time.Millisecond,
	}
}

func devCmd(ctx context.Context, dir, pkg string, args []string, e env) int {
	set := flag.NewFlagSet("origo dev", flag.ContinueOnError)
	set.SetOutput(e.stderr)
	grace := set.Duration("grace", 10*time.Second, "how long a restart waits for the app to stop before killing it")
	noCheck := set.Bool("no-check", false, "do not run the analyzer after each build")
	var exts, exclude listFlag
	set.Var(&exts, "watch-ext", "also watch files with these comma-separated extensions, such as svg,png (repeatable)")
	set.Var(&exclude, "exclude", "do not watch these comma-separated directories: a name such as tmp anywhere, a path such as web/dist from the module root (repeatable)")
	set.Usage = func() {
		_, _ = io.WriteString(e.stderr, devUsage)
		set.PrintDefaults()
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
	if h.scan == nil {
		h.scan = w.scan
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
	d := &devLoop{dir: dir, pkg: pkg, root: m.Root, args: set.Args(), e: e, h: h, grace: *grace, check: !*noCheck}
	return d.run(ctx)
}

type devLoop struct {
	dir, pkg, root string
	args           []string
	e              env
	h              devHooks
	grace          time.Duration
	check          bool

	app         process
	cleanup     func() // removes the running app's binary, when set
	stopCheck   context.CancelFunc
	checks      sync.WaitGroup
	printMu     sync.Mutex
	lastPrinted string
}

func (d *devLoop) logf(format string, args ...any) {
	d.printMu.Lock()
	defer d.printMu.Unlock()
	_, _ = fmt.Fprintf(d.e.stderr, "origo dev: "+format+"\n", args...)
}

func (d *devLoop) run(ctx context.Context) int {
	defer d.stop()
	seen, err := d.h.scan(d.root)
	if err != nil {
		d.logf("%v", err)
		return 1
	}
	d.rebuild(ctx)
	tick := time.NewTicker(d.h.interval)
	defer tick.Stop()
	for {
		var exited <-chan struct{}
		if d.app != nil {
			exited = d.app.Done()
		}
		select {
		case <-ctx.Done():
			return 0
		case <-exited:
			d.logf("the app exited with status %d; waiting for a change", d.app.ExitCode())
			d.app = nil
			d.dropBinary()
		case <-tick.C:
			now, err := d.h.scan(d.root)
			if err != nil {
				d.logf("%v", err)
				continue
			}
			if now == seen {
				continue
			}
			// Wait until the files stop changing, so a save of many files or a
			// formatter's rewrite builds once.
			for {
				select {
				case <-ctx.Done():
					return 0
				case <-time.After(d.h.quiet):
				}
				settled, err := d.h.scan(d.root)
				if err != nil || settled == now {
					break
				}
				now = settled
			}
			seen = now
			d.rebuild(ctx)
		}
	}
}

// rebuild builds the app and, if that works, replaces the running one.
func (d *devLoop) rebuild(ctx context.Context) {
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
	app, err := d.h.spawn(d.dir, bin, d.args, d.e)
	if err != nil {
		if cleanup != nil {
			cleanup()
		}
		d.logf("%v", err)
		return
	}
	d.app, d.cleanup = app, cleanup
	if d.check {
		d.runCheck(ctx)
	}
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
		var b strings.Builder
		if err != nil {
			fmt.Fprintf(&b, "origo check: %v\n", err)
		}
		for _, diag := range diags {
			fmt.Fprintf(&b, "origo check: %s\n", diag)
		}
		d.printMu.Lock()
		defer d.printMu.Unlock()
		// The same findings after every save would drown the app's output.
		if b.String() != d.lastPrinted {
			d.lastPrinted = b.String()
			if b.Len() == 0 {
				b.WriteString("origo check: no findings\n")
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
	d.stopApp()
	d.checks.Wait()
}

// defaultExts are the extensions dev watches besides go.mod, go.sum and .env
// files: Go and the files an app usually embeds.
var defaultExts = []string{".go", ".html", ".gohtml", ".tmpl", ".css", ".js", ".sql", ".json", ".yaml", ".yml", ".toml"}

// skippedDirs are never walked, wherever they are.
var skippedDirs = []string{"node_modules", "testdata", "vendor"}

// watchSet is what dev watches: files by extension, under every directory but
// the excluded ones.
type watchSet struct {
	exts  map[string]bool
	names map[string]bool // excluded directory names, anywhere
	paths map[string]bool // excluded directories, slash-separated from the root
}

// newWatchSet adds extensions (with or without the dot) to the defaults, and
// excludes directories: a name such as tmp anywhere, a path such as web/dist
// from the module root.
func newWatchSet(exts, exclude []string) (watchSet, error) {
	w := watchSet{exts: map[string]bool{}, names: map[string]bool{}, paths: map[string]bool{}}
	for _, ext := range defaultExts {
		w.exts[ext] = true
	}
	for _, name := range skippedDirs {
		w.names[name] = true
	}
	for _, ext := range exts {
		ext = "." + strings.ToLower(strings.TrimPrefix(ext, "."))
		if ext == "." || strings.ContainsAny(ext[1:], `./\*?`) {
			return watchSet{}, fmt.Errorf("--watch-ext %q: want an extension, such as svg", ext[1:])
		}
		w.exts[ext] = true
	}
	for _, dir := range exclude {
		dir = strings.TrimSuffix(filepath.ToSlash(dir), "/")
		if dir == "" || dir == "." || path.IsAbs(dir) || path.Clean(dir) != dir || dir == ".." || strings.HasPrefix(dir, "../") {
			return watchSet{}, fmt.Errorf("--exclude %q: want a directory inside the module, such as tmp or web/dist", dir)
		}
		if strings.Contains(dir, "/") {
			w.paths[dir] = true
		} else {
			w.names[dir] = true
		}
	}
	return w, nil
}

// watched reports whether a change to the file restarts the app.
func (w watchSet) watched(name string) bool {
	if name == "go.mod" || name == "go.sum" || name == ".env" || strings.HasPrefix(name, ".env.") {
		return true
	}
	return w.exts[strings.ToLower(filepath.Ext(name))]
}

// skipped reports whether dev walks past the directory rel, relative to the root.
func (w watchSet) skipped(rel, name string) bool {
	return strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_") || w.names[name] || w.paths[rel]
}

// scan fingerprints the watched files under root by path, size and
// modification time.
func (w watchSet) scan(root string) (string, error) {
	h := sha256.New()
	err := filepath.WalkDir(root, func(p string, entry fs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) { // removed while walking
				return nil
			}
			return err
		}
		name := entry.Name()
		if entry.IsDir() {
			if p != root {
				rel, _ := filepath.Rel(root, p)
				if w.skipped(filepath.ToSlash(rel), name) {
					return filepath.SkipDir
				}
			}
			return nil
		}
		if !entry.Type().IsRegular() || !w.watched(name) {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		}
		_, _ = fmt.Fprintf(h, "%s\x00%d\x00%d\n", p, info.Size(), info.ModTime().UnixNano())
		return nil
	})
	return hex.EncodeToString(h.Sum(nil)), err
}

// childProcess is an app started with os/exec.
type childProcess struct {
	cmd  *exec.Cmd
	done chan struct{}
	code int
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
