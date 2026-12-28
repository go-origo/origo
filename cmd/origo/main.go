// Command origo runs the commands of an origo app from its source tree: it builds
// the app with the Go toolchain and runs the binary with the remaining arguments,
// so that
//
//	origo route:list --channel=mcp
//
// is go build followed by ./app route:list --channel=mcp. Every app answers
// route:list, route:show, manifest:dump, about and env:check; any other command,
// such as migrate:status, is the app's own. On Unix origo replaces itself with the
// app, so the terminal, the signals and the exit status are the app's; elsewhere
// the app runs as a child with origo's standard streams and exit status.
//
// Install it with:
//
//	go install github.com/go-origo/origo/cmd/origo@latest
//
// origo new creates an app, and origo check finds mistakes without running it.
//
// It builds and runs the code of the module it is pointed at, as go run does, so
// use it on modules you trust.
package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strings"
	"syscall"
	"time"

	"github.com/go-origo/origo/internal/scaffold"
)

func main() {
	os.Exit(run(context.Background(), os.Args[1:], env{
		stdin: os.Stdin, stdout: os.Stdout, stderr: os.Stderr,
		build: goBuild, start: runApp, cacheDir: appCacheDir,
	}))
}

// env is what run needs from the system, so tests can replace the build and the
// way the app runs.
type env struct {
	stdin          io.Reader
	stdout, stderr io.Writer
	// build compiles pkg in dir and returns the path of the binary and a cleanup
	// to call once the binary no longer runs, or nil.
	build func(ctx context.Context, dir, pkg string, stderr io.Writer) (bin string, cleanup func(), err error)
	// start runs bin in dir with args and returns its exit status. runApp replaces
	// origo with the app where the system can.
	start func(ctx context.Context, dir, bin string, args []string, e env) int
	// clock is the time generators use, time.Now when nil.
	clock func() time.Time
	// goTool replaces the go command that origo new and add run in dir, when set.
	goTool func(ctx context.Context, dir string, args []string, e env) error
	// dev replaces what origo dev watches and runs, when set.
	dev *devHooks
	// cacheDir returns the directory where origo keeps the app's binary and the
	// manifest completion reads; nil keeps no manifest.
	cacheDir func(dir, pkg string) (string, error)
	// probe, when set, receives a command's flags once it defines them, and the
	// command returns without parsing: completion reads the flags this way.
	probe func(*flag.FlagSet)
}

// probed hands set to e.probe, if completion asks for it, and reports whether
// the command must return.
func probed(set *flag.FlagSet, e env) bool {
	if e.probe == nil {
		return false
	}
	e.probe(set)
	return true
}

func (e env) now() time.Time {
	if e.clock != nil {
		return e.clock()
	}
	return time.Now()
}

func (e env) runGo(ctx context.Context, dir string, args []string) error {
	if e.goTool != nil {
		return e.goTool(ctx, dir, args, e)
	}
	cmd := exec.CommandContext(ctx, "go", args...) //nolint:gosec // G204: the go commands of a recipe
	var msg bytes.Buffer
	w := io.MultiWriter(e.stderr, &msg)
	cmd.Dir, cmd.Stdout, cmd.Stderr = dir, w, w
	err := cmd.Run()
	if err != nil && strings.Contains(msg.String(), "does not contain package github.com/go-origo/origo") {
		return errors.Join(err, errLacksModule)
	}
	return err
}

// errLacksModule is the failure of a recipe newer than the origo version of the app.
var errLacksModule = errors.New("this version of origo lacks a module the app asks for: use a newer version, or leave the feature out")

// install runs the go commands of plan in dir until one fails, which it reports. It
// returns those that did not work or run.
func (e env) install(ctx context.Context, cmd, dir string, plan *scaffold.Plan) [][]string {
	for i, args := range plan.Run {
		_, _ = fmt.Fprintf(e.stdout, "run go %s\n", strings.Join(args, " "))
		if err := e.runGo(ctx, dir, args); err != nil {
			_, _ = fmt.Fprintf(e.stderr, "origo %s: go %s: %v\nThe files are written: fix the cause, then run what is left under Next.\n", cmd, args[0], err)
			return plan.Run[i:]
		}
	}
	return nil
}

// goCommands are go commands as typed, one a line.
func goCommands(run [][]string) string {
	var b strings.Builder
	for _, args := range run {
		b.WriteString("go " + strings.Join(args, " ") + "\n")
	}
	return b.String()
}

const usage = `usage: origo [-C dir] [-p package] <command> [arguments]

origo builds the app in the current directory and runs it with the command:
"origo route:list" is "go build && ./app route:list".

Flags, before the command:
  -C dir       run in dir, as go -C does
  -p package   the app's main package (default ".")
  --           end of origo's flags: the next word is the app's, even "help";
               "origo --" alone runs the app without arguments, so it serves

Commands every app has:
  route:list     list the commands and their bindings on each channel
  route:show     show one command's inputs, outputs and errors by channel
  manifest:dump  write the app's manifest as JSON
  about          show the app, Go and origo versions, channels and modules
  command:call   run one command with a JSON input and print its result
  env:check      check the environment the configuration reads
  deploy:check   report what the configuration lacks for production
  event:list     list the events, who may subscribe and who listens
                 (--dispatches adds where the source dispatches them)
  openapi:dump   write the HTTP OpenAPI document (-o file); with --ts file origo
                 also writes its TypeScript types with openapi-typescript, through
                 bunx, pnpm dlx or npx
  proto:dump     write the gRPC .proto files (-o dir)
  schedule:list  list the cron jobs and their next run
  schedule:run   run one cron job now, with the modules started
  schedule:clear-cache [job]
                 release the overlap lock of a cron job that hangs, or all of them

Any other command is the app's own, such as "origo migrate:status".

Commands of origo itself:
  new            create an app with accounts, a database and more, or a
                 --minimal one (see "origo new -h")
  dev            rebuild and restart the app on every change, with --migrate
                 after its migrations (see "origo dev -h")
  make:command   write a command and its test (see "origo make:command -h")
  make:migration write a migration (see "origo make:migration -h")
  make:model     write a model, with --migration and --factory (see "origo make:model -h")
  make:event     write a domain event and its test (see "origo make:event -h")
  make:middleware
                 write middleware and its test
  make:job       write a scheduled command and its test (--schedule)
  make:module    write a package that registers an origo module
  make:resource  write a model and its CRUD commands with their test
  make:test      write a parity test for an existing command (--channels)
  add            add a feature or driver to an app, such as auth, queue or
                 mail/resend: files, wiring, variables and modules
                 (see "origo add -h")
  model:show     describe a model's table, columns, relationships and hooks
  check          find mistakes without running the app: the origo analyzer and
                 go vet, plus the app's manifest with --app (see "origo check -h")
  diff           compare the app's contract with a saved manifest:dump, failing
                 on breaking changes (see "origo diff -h")
  client:ts      write a typed TypeScript client of the HTTP commands (-o file);
                 with --check fail when the file is out of date
  completion     print the shell completion script: bash, zsh, fish or
                 powershell (see "origo completion -h")
  version        print the version of origo
  help           show this help
`

// ownCommands are the commands origo runs itself, but completion, version and
// help.
var ownCommands = map[string]func(ctx context.Context, dir, pkg string, args []string, e env) int{
	"check": checkCmd,
	"diff":  diffCmd,
	"dev":   devCmd,
	"new":   func(ctx context.Context, dir, _ string, args []string, e env) int { return newCmd(ctx, dir, args, e) },
	"make:command": func(_ context.Context, dir, _ string, args []string, e env) int {
		return makeCommandCmd(dir, args, e)
	},
	"make:migration": func(_ context.Context, dir, _ string, args []string, e env) int {
		return makeMigrationCmd(dir, args, e)
	},
	"make:model": func(_ context.Context, dir, _ string, args []string, e env) int { return makeModelCmd(dir, args, e) },
	"make:event": func(_ context.Context, dir, _ string, args []string, e env) int { return makeEventCmd(dir, args, e) },
	"make:middleware": func(_ context.Context, dir, _ string, args []string, e env) int {
		return makeMiddlewareCmd(dir, args, e)
	},
	"make:job":      func(_ context.Context, dir, _ string, args []string, e env) int { return makeJobCmd(dir, args, e) },
	"make:resource": func(_ context.Context, dir, _ string, args []string, e env) int { return makeResourceCmd(dir, args, e) },
	"make:module":   func(_ context.Context, dir, _ string, args []string, e env) int { return makeModuleCmd(dir, args, e) },
	"make:test":     func(_ context.Context, dir, _ string, args []string, e env) int { return makeTestCmd(dir, args, e) },
	"add":           func(ctx context.Context, dir, _ string, args []string, e env) int { return addCmd(ctx, dir, args, e) },
	"model:show": func(ctx context.Context, dir, _ string, args []string, e env) int {
		return modelShowCmd(ctx, dir, args, e)
	},
	"client:ts": clientCmd,
}

// generators are the make: commands, for suggestions.
var generators = []string{"make:command", "make:event", "make:job", "make:middleware", "make:migration", "make:model", "make:module", "make:resource", "make:test"}

func suggestGenerator(cmd string) string {
	best, dist := "", 4
	for _, g := range generators {
		if d := editDistance(cmd, g); d < dist {
			best, dist = g, d
		}
	}
	if best == "" {
		return ": one of " + strings.Join(generators, ", ")
	}
	return " (did you mean " + best + "?)"
}

func editDistance(a, b string) int {
	prev := make([]int, len(b)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(a); i++ {
		cur := make([]int, len(b)+1)
		cur[0] = i
		for j := 1; j <= len(b); j++ {
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}
			cur[j] = min(prev[j]+1, cur[j-1]+1, prev[j-1]+cost)
		}
		prev = cur
	}
	return prev[len(b)]
}

// reserved names commands that origo itself will run, so they are never forwarded.
func reserved(cmd string) bool {
	return strings.HasPrefix(cmd, "make:")
}

func run(ctx context.Context, args []string, e env) int {
	dir, pkg := ".", "."
	forward := false
	for len(args) > 0 && !forward && strings.HasPrefix(args[0], "-") {
		name, value, hasValue := strings.Cut(args[0], "=")
		switch name {
		case "--":
			forward = true
			args = args[1:]
			continue
		case "-h", "-help", "--help":
			writeMainUsage(e.stdout)
			return 0
		case "-C", "--C", "-p", "--p":
		default:
			return fail(e, "unknown flag %s", args[0])
		}
		if !hasValue {
			if len(args) < 2 {
				return fail(e, "flag %s needs a value", name)
			}
			value, args = args[1], args[1:]
		}
		args = args[1:]
		if strings.TrimLeft(name, "-") == "C" {
			dir = value
		} else {
			pkg = value
		}
		if strings.HasPrefix(value, "-") {
			return fail(e, "%s %q: a directory or package cannot start with '-'", name, value)
		}
	}
	if len(args) == 0 && !forward {
		writeMainUsage(e.stdout)
		return 0
	}
	if !forward && len(args) > 0 {
		switch cmd := args[0]; {
		case cmd == "help":
			writeMainUsage(e.stdout)
			return 0
		case cmd == "completion":
			return completionCmd(args[1:], e)
		case cmd == "__complete":
			return completeCmd(ctx, dir, pkg, args[1:], e)
		case ownCommands[cmd] != nil:
			return ownCommands[cmd](ctx, dir, pkg, args[1:], e)
		case cmd == "version":
			_, _ = fmt.Fprintf(e.stdout, "origo %s %s\n", version(), runtime.Version())
			return 0
		case reserved(cmd):
			return fail(e, "unknown generator %s%s", cmd, suggestGenerator(cmd))
		case cmd == "event:list":
			if code, ok := eventsCmd(ctx, dir, pkg, args[1:], e); ok {
				return code
			}
		case cmd == "openapi:dump":
			if code, ok := openapiTS(ctx, dir, pkg, args[1:], e); ok {
				return code
			}
		}
	}
	bin, cleanup, err := e.build(ctx, dir, pkg, e.stderr)
	if err != nil {
		_, _ = fmt.Fprintf(e.stderr, "origo: %v\n", err)
		return 1
	}
	if cleanup != nil {
		defer cleanup()
	}
	return e.start(ctx, dir, bin, args, e)
}

func fail(e env, format string, args ...any) int {
	_, _ = fmt.Fprintf(e.stderr, "origo: "+format+"\n", args...)
	_, _ = fmt.Fprintln(e.stderr, `run "origo help" for usage`)
	return 2
}

// runChild runs the app as a child process and returns its exit status, for systems
// where origo cannot replace itself with the app. The console sends Ctrl-C to the
// app too, so origo only keeps it from stopping origo; it neither ignores it, which
// the app would inherit, nor sends it again, which would skip the app's graceful
// shutdown.
func runChild(ctx context.Context, dir, bin string, args []string, e env) int {
	cmd := exec.CommandContext(ctx, bin, args...) //nolint:gosec // G204: runs the app binary origo just built, as go run does
	cmd.Dir = dir
	cmd.Stdin, cmd.Stdout, cmd.Stderr = e.stdin, e.stdout, e.stderr
	interrupts := make(chan os.Signal, 1)
	signal.Notify(interrupts, os.Interrupt)
	defer signal.Stop(interrupts)
	done := make(chan struct{})
	defer close(done)
	go func() {
		for {
			select {
			case <-interrupts:
			case <-done:
				return
			}
		}
	}()
	err := cmd.Run()
	if err == nil {
		return 0
	}
	if exit, ok := errors.AsType[*exec.ExitError](err); ok {
		if ws, ok := exit.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
			return 128 + int(ws.Signal())
		}
		return exit.ExitCode()
	}
	_, _ = fmt.Fprintf(e.stderr, "origo: %v\n", err)
	return 1
}

// goBuild builds pkg into the user cache, one binary per app directory and package,
// so the Go build cache makes a rebuild of unchanged code fast. It builds into a new
// directory and renames the binary, so concurrent runs never execute a half-written
// binary. Where a running binary cannot be replaced (Windows), it runs the new one
// from its own directory, which the cleanup removes.
func goBuild(ctx context.Context, dir, pkg string, stderr io.Writer) (string, func(), error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", nil, err
	}
	out, err := appCacheDir(dir, pkg)
	if err != nil {
		return "", nil, err
	}
	if err := os.MkdirAll(out, 0o700); err != nil { //nolint:gosec // G703: out is the user cache plus a hash
		return "", nil, err
	}
	name := "app"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	tmp, err := os.MkdirTemp(out, "build-")
	if err != nil {
		return "", nil, err
	}
	cleanup := func() { _ = os.RemoveAll(tmp) } //nolint:gosec // G703: tmp is a fresh directory under out
	built := filepath.Join(tmp, name)
	cmd := exec.CommandContext(ctx, "go", "build", "-o", built, pkg) //nolint:gosec // G204: builds the package the user named, as go build does
	cmd.Dir = abs
	cmd.Stdout, cmd.Stderr = stderr, stderr
	if err := cmd.Run(); err != nil {
		cleanup()
		return "", nil, fmt.Errorf("go build %s in %s: %w", pkg, abs, err)
	}
	bin := filepath.Join(out, name)
	if err := os.Rename(built, bin); err != nil { //nolint:gosec // G703: both paths are under out
		return built, cleanup, nil //nolint:nilerr // bin is busy, such as a running app on Windows: run the new binary from its own directory
	}
	cleanup()
	return bin, nil, nil
}

// appCacheDir is the directory of the user cache where origo keeps the binary of
// the app in dir and its manifest, one per app directory and package.
func appCacheDir(dir, pkg string) (string, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	cache, err := os.UserCacheDir()
	if err != nil {
		return "", fmt.Errorf("no cache directory for the app binary: %w", err)
	}
	sum := sha256.Sum256([]byte(abs + "\x00" + pkg))
	return filepath.Join(cache, "origo", "build", hex.EncodeToString(sum[:8])), nil
}

func version() string {
	bi, ok := debug.ReadBuildInfo()
	if !ok || bi.Main.Version == "" {
		return "(devel)"
	}
	return bi.Main.Version
}
