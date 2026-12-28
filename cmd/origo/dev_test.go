package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-origo/origo/internal/check"
)

// devApp is a process that stops when interrupted, unless stubborn.
type devApp struct {
	bin         string
	stubborn    bool
	mu          sync.Mutex
	interrupted int
	killed      bool
	done        chan struct{}
	once        sync.Once
}

func (a *devApp) Interrupt() {
	a.mu.Lock()
	a.interrupted++
	a.mu.Unlock()
	if !a.stubborn {
		a.exit()
	}
}
func (a *devApp) Kill() {
	a.mu.Lock()
	a.killed = true
	a.mu.Unlock()
	a.exit()
}
func (a *devApp) exit()                 { a.once.Do(func() { close(a.done) }) }
func (a *devApp) Done() <-chan struct{} { return a.done }
func (a *devApp) ExitCode() int         { return 3 }

// devRig drives origo dev: its files change when the test says, and its
// builds fail when the test says.
type devRig struct {
	mu        sync.Mutex
	changes   chan struct{}
	failBuild bool
	// migrated are the binaries whose migrations ran, and failMigrate makes them fail.
	migrated    []string
	failMigrate bool
	// apply are the migrations the next run applies, and pending those that did not run.
	apply, pending []string
	migrateErr     error
	builds         int
	cleaned        int
	apps           []*devApp
	stubborn       bool
	stderr         syncBuffer
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func (r *devRig) change() { r.changes <- struct{}{} }

func (r *devRig) set(f func()) {
	r.mu.Lock()
	f()
	r.mu.Unlock()
}

func (r *devRig) state() (builds, cleaned int, apps []*devApp) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.builds, r.cleaned, append([]*devApp(nil), r.apps...)
}

func (r *devRig) env(t *testing.T) env {
	return env{
		stdin: strings.NewReader(""), stdout: io.Discard, stderr: &r.stderr,
		build: func(context.Context, string, string, io.Writer) (string, func(), error) {
			r.mu.Lock()
			defer r.mu.Unlock()
			r.builds++
			if r.failBuild {
				return "", nil, errors.New("syntax error")
			}
			return "bin" + string(rune('0'+r.builds)), func() {
				r.mu.Lock()
				r.cleaned++
				r.mu.Unlock()
			}, nil
		},
		dev: &devHooks{
			watch: func(ctx context.Context, _ string, changed chan<- struct{}) error {
				for {
					select {
					case <-ctx.Done():
						return nil
					case <-r.changes:
						changed <- struct{}{}
					}
				}
			},
			spawn: func(_, bin string, args []string, _ env) (process, error) {
				r.mu.Lock()
				defer r.mu.Unlock()
				if len(args) != 1 || args[0] != "serve" {
					t.Errorf("args = %q", args)
				}
				app := &devApp{bin: bin, stubborn: r.stubborn, done: make(chan struct{})}
				r.apps = append(r.apps, app)
				return app, nil
			},
			migrate: func(_ context.Context, _, bin string, _ env) ([]string, error) {
				r.mu.Lock()
				defer r.mu.Unlock()
				if len(r.apps) > 0 && r.apps[len(r.apps)-1].interrupted == 0 {
					t.Error("the migrations ran beside the app")
				}
				r.migrated = append(r.migrated, bin)
				if r.failMigrate {
					return []string{"one"}, errors.New("exit status 1")
				}
				applied := r.apply
				r.apply = nil
				return applied, r.migrateErr
			},
			pending: func(context.Context, string, string, env) ([]string, error) {
				r.mu.Lock()
				defer r.mu.Unlock()
				return r.pending, nil
			},
			analyze: func(context.Context, string) ([]check.Diagnostic, error) {
				return []check.Diagnostic{{File: "x.go", Line: 1, Message: "unregistered origo command X"}}, nil
			},
			quiet: 20 * time.Millisecond,
		},
	}
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for range 2000 {
		if ok() {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

// TestDev runs on a fake clock: on the real one, a busy machine can pause longer
// than quiet between two changes of a burst, which then builds twice.
func TestDev(t *testing.T) {
	// The first Notify of a process starts a goroutine that never ends: not in the bubble.
	c := make(chan os.Signal, 1)
	signal.Notify(c, os.Interrupt)
	signal.Stop(c)
	synctest.Test(t, testDev)
}

func testDev(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	r := &devRig{changes: make(chan struct{})}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel() // a failure must end dev too, or the bubble panics
	code := make(chan int, 1)
	go func() { code <- run(ctx, []string{"-C", dir, "dev", "--grace=50ms", "--", "serve"}, r.env(t)) }()

	eventually(t, "the first app", func() bool { _, _, apps := r.state(); return len(apps) == 1 })
	eventually(t, "the background check", func() bool {
		return strings.Contains(r.stderr.String(), "origo check: x.go:1: unregistered origo command X")
	})

	// A change rebuilds, stops the running app, then starts the new one.
	r.change()
	eventually(t, "a restart", func() bool { _, _, apps := r.state(); return len(apps) == 2 })
	builds, cleaned, apps := r.state()
	if builds != 2 || cleaned != 1 || apps[0].interrupted != 1 || apps[1].bin != "bin2" {
		t.Fatalf("after a change: builds %d, cleaned %d, first interrupted %d, second %s", builds, cleaned, apps[0].interrupted, apps[1].bin)
	}

	// A failed build leaves the running app alone.
	r.set(func() { r.failBuild = true })
	r.change()
	eventually(t, "the failed build", func() bool {
		return strings.Contains(r.stderr.String(), "build failed, the app keeps running: syntax error")
	})
	if _, _, apps := r.state(); len(apps) != 2 || apps[1].interrupted != 0 {
		t.Fatal("a failed build touched the app")
	}

	// A burst of changes builds once, after it settles.
	r.set(func() { r.failBuild = false })
	before, _, _ := r.state()
	for range 5 {
		r.change()
		time.Sleep(5 * time.Millisecond)
	}
	eventually(t, "the restart after the burst", func() bool { _, _, apps := r.state(); return len(apps) == 3 })
	time.Sleep(60 * time.Millisecond)
	if after, _, _ := r.state(); after != before+1 {
		t.Fatalf("a burst built %d times", after-before)
	}

	// An app that ignores the interrupt is killed after grace.
	r.set(func() { r.stubborn = true })
	r.change()
	eventually(t, "the stubborn app", func() bool { _, _, apps := r.state(); return len(apps) == 4 })
	r.change()
	eventually(t, "the kill", func() bool { _, _, apps := r.state(); return len(apps) == 5 && apps[3].killed })
	if !strings.Contains(r.stderr.String(), "did not stop within 50ms: killing it") {
		t.Fatal(r.stderr.String())
	}

	// An app that exits by itself is reported; the next change starts it again.
	_, _, apps = r.state()
	apps[4].exit()
	eventually(t, "the exit report", func() bool { return strings.Contains(r.stderr.String(), "the app exited with status 3") })

	// Ctrl-C stops the app and dev exits 0.
	cancel()
	select {
	case c := <-code:
		if c != 0 {
			t.Fatalf("exit %d", c)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("dev did not stop")
	}
	if _, cleaned, _ := r.state(); cleaned != 5 {
		t.Errorf("cleaned %d binaries, want all 5", cleaned)
	}
}

// TestDevMigrate runs the migrations between two runs of the app, and starts none after a
// failure.
func TestDevMigrate(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	r := &devRig{changes: make(chan struct{})}
	ctx, cancel := context.WithCancel(context.Background())
	code := make(chan int, 1)
	go func() { code <- run(ctx, []string{"-C", dir, "dev", "--migrate", "--", "serve"}, r.env(t)) }()
	eventually(t, "the first app", func() bool { _, _, apps := r.state(); return len(apps) == 1 })

	r.set(func() { r.failMigrate = true })
	r.change()
	eventually(t, "the failed migration", func() bool {
		return strings.Contains(r.stderr.String(), "migrated one\n") &&
			strings.Contains(r.stderr.String(), "the migrations failed (exit status 1), so the app does not start; waiting for a change")
	})
	if _, cleaned, apps := r.state(); len(apps) != 1 || cleaned != 2 {
		t.Fatalf("%d apps started, %d binaries cleaned", len(apps), cleaned)
	}
	r.set(func() { r.failMigrate = false })
	r.change()
	eventually(t, "the second app", func() bool { _, _, apps := r.state(); return len(apps) == 2 })
	cancel()
	if c := <-code; c != 0 {
		t.Fatalf("exit %d", c)
	}
	if want := []string{"bin1", "bin2", "bin3"}; !slices.Equal(r.migrated, want) {
		t.Errorf("migrated %q, want %q", r.migrated, want)
	}
}

// A migration waits until it is filled in, and dev says when one it ran has changed.
func TestDevMigrateWaitsForAnEmptyMigration(t *testing.T) {
	dir := t.TempDir()
	const name = "2026_12_28_090000_add_note_to_orders_table"
	write := func(body string) {
		t.Helper()
		src := "package migrations\n\nfunc addNoteToOrdersTable(ctx context.Context) error {\n\treturn schema.Table(ctx, \"orders\", func(t *schema.Blueprint) {\n" + body + "\t})\n}\n"
		if err := os.WriteFile(filepath.Join(dir, "database", "migrations", name+".go"), []byte(src), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(filepath.Join(dir, "database", "migrations"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	write("\t\t// Add the changes.\n")
	r := &devRig{changes: make(chan struct{}), pending: []string{name}}
	ctx, cancel := context.WithCancel(context.Background())
	code := make(chan int, 1)
	go func() { code <- run(ctx, []string{"-C", dir, "dev", "--migrate", "--", "serve"}, r.env(t)) }()
	apps := func(n int) func() bool {
		return func() bool { _, _, apps := r.state(); return len(apps) == n }
	}
	eventually(t, "the first app", apps(1))
	if out := r.stderr.String(); !strings.Contains(out, name+" is empty, so no migration runs until you fill it in") || len(r.migrated) > 0 {
		t.Fatalf("migrated %q:\n%s", r.migrated, out)
	}

	write("\t\tt.String(\"note\").Nullable()\n")
	r.set(func() { r.pending, r.apply = nil, []string{name} })
	r.change()
	eventually(t, "the second app", apps(2))
	if out := r.stderr.String(); !strings.Contains(out, "migrated "+name+"\n") || strings.Contains(out, "changed after it ran") {
		t.Fatal(out)
	}

	write("\t\tt.Text(\"note\").Nullable()\n")
	r.change()
	eventually(t, "the third app", apps(3))
	r.change()
	eventually(t, "the fourth app", apps(4))
	if out := r.stderr.String(); strings.Count(out, name+" changed after it ran, so the change is not in the database: origo migrate:fresh") != 1 {
		t.Fatal(out)
	}

	// Emptied again: it ran, so it holds nothing up.
	write("")
	r.set(func() { r.migrateErr = errNoMigrate })
	r.change()
	eventually(t, "the app without migrate", apps(5))
	if out := r.stderr.String(); !strings.Contains(out, "the app has no migrate command, so --migrate does nothing") {
		t.Fatal(out)
	}
	r.set(func() { r.migrateErr = errMigrateAsks })
	r.change()
	eventually(t, "the refusal", func() bool {
		return strings.Contains(r.stderr.String(), "origo migrate asks before it writes to this database")
	})
	cancel()
	if c := <-code; c != 0 {
		t.Fatalf("exit %d", c)
	}
	if !apps(5)() {
		t.Error("the app started though migrate asks")
	}
}

func TestMigrateApp(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the app is a shell script")
	}
	t.Setenv("CLI_YES", "")
	for _, c := range []struct {
		script  string
		applied []string
		err     string
		stderr  string
	}{
		{`echo "{\"target\": \"$*\", \"applied\": [{\"name\": \"one\"}, {\"name\": \"two\"}]}"; echo log >&2`, []string{"one", "two"}, "", "log\n"},
		{`echo '{"applied": []}'`, []string{}, "", ""},
		{`echo "error: $* $CLI_YES" >&2; exit 3`, nil, "exit status 3", "error: migrate \n"},
		{`printf 'Write to the production database? [y/N]: ' >&2; read answer || echo 'error: command aborted' >&2; exit 2`, nil, errMigrateAsks.Error(), ""},
		{`echo "error: unknown command: $*" >&2; exit 2`, nil, errNoMigrate.Error(), ""},
		{`echo done`, nil, "not that of origo/database/migrate", ""},
	} {
		dir := t.TempDir()
		bin := filepath.Join(dir, "app")
		if err := os.WriteFile(bin, []byte("#!/bin/sh\n"+c.script+"\n"), 0o700); err != nil {
			t.Fatal(err)
		}
		var stderr bytes.Buffer
		applied, err := migrateApp(t.Context(), dir, bin, env{stderr: &stderr})
		if !slices.Equal(applied, c.applied) || stderr.String() != c.stderr || (err == nil) != (c.err == "") || err != nil && !strings.Contains(err.Error(), c.err) {
			t.Errorf("%s: %q, %v, stderr %q", c.script, applied, err, &stderr)
		}
	}
	bin := filepath.Join(t.TempDir(), "app")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\necho '{\"migrations\": [{\"name\": \"one\", \"status\": \"applied\"}, {\"name\": \"two\", \"status\": \"pending\"}]}'\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	if pending, err := pendingApp(t.Context(), t.TempDir(), bin, env{stderr: io.Discard}); err != nil || !slices.Equal(pending, []string{"two"}) {
		t.Errorf("pending %q, %v", pending, err)
	}
}

func TestDevScan(t *testing.T) {
	root := t.TempDir()
	write := func(name, body string) {
		t.Helper()
		full := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(full), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	w, err := newWatchSet([]string{"svg", ".PNG"}, []string{"tmp", "web/dist/"})
	if err != nil {
		t.Fatal(err)
	}
	write("go.mod", "module x\n")
	base, err := w.scan(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, ignored := range []string{
		"app.log", ".git/HEAD.go", "node_modules/x.js", "testdata/x.go", "_tmp/x.go", "vendor/x.go", "store.db",
		"tmp/x.go", "cmd/tmp/x.go", "web/dist/app.js", "icon.gif",
	} {
		write(ignored, "x")
		if got, _ := w.scan(root); got != base {
			t.Errorf("%s changed the fingerprint", ignored)
		}
	}
	for _, name := range []string{"main.go", "ui/index.html", ".env", ".env.local", "db/q.sql", "logo.svg", "ui/a.png", "dist/x.js", "web/x.js"} {
		write(name, "x")
		got, _ := w.scan(root)
		if got == base {
			t.Errorf("%s did not change the fingerprint", name)
		}
		base = got
	}
	// Without the flags, the extra extensions are not watched.
	plain, err := newWatchSet(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	before, _ := plain.scan(root)
	write("other.svg", "x")
	if after, _ := plain.scan(root); after != before {
		t.Error("svg watched without --watch-ext")
	}
	for _, c := range []struct{ exts, exclude []string }{
		{[]string{"*.svg"}, nil}, {[]string{"a/b"}, nil}, {[]string{""}, nil},
		{nil, []string{"../up"}}, {nil, []string{"/abs"}}, {nil, []string{"."}},
	} {
		if _, err := newWatchSet(c.exts, c.exclude); err == nil {
			t.Errorf("%v %v accepted", c.exts, c.exclude)
		}
	}
	if code, _, errOut := runOrigo(t, "-C", root, "dev", "--watch-ext=a/b"); code != 2 || !strings.Contains(errOut, "--watch-ext") {
		t.Errorf("bad --watch-ext: exit %d: %s", code, errOut)
	}
}

func TestDevRealApp(t *testing.T) {
	if testing.Short() {
		t.Skip("builds and runs an app")
	}
	// A module of its own, outside any workspace the tests run in.
	t.Setenv("GOWORK", "off")
	dir := t.TempDir()
	write := func(body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module x\n\ngo 1.27\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// The app prints its version, then waits for the interrupt and says so.
	app := `package main

import (
	"fmt"
	"os"
	"os/signal"
)

func main() {
	c := make(chan os.Signal, 1)
	signal.Notify(c, os.Interrupt)
	fmt.Println("up VERSION")
	<-c
	fmt.Println("down VERSION")
}
`
	write(strings.ReplaceAll(app, "VERSION", "v1"))
	var out syncBuffer
	var errOut syncBuffer
	e := env{stdin: strings.NewReader(""), stdout: &out, stderr: &errOut, build: goBuild}
	h := defaultDevHooks()
	h.quiet = 50 * time.Millisecond
	e.dev = &h
	ctx, cancel := context.WithCancel(context.Background())
	code := make(chan int, 1)
	go func() { code <- run(ctx, []string{"-C", dir, "dev", "--no-check"}, e) }()
	eventually2 := func(what string, ok func() bool) {
		t.Helper()
		deadline := time.Now().Add(60 * time.Second)
		for !ok() {
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting for %s:\n%s%s", what, out.String(), errOut.String())
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	eventually2("v1", func() bool { return strings.Contains(out.String(), "up v1") })
	write(strings.ReplaceAll(app, "VERSION", "v2"))
	eventually2("v2", func() bool { return strings.Contains(out.String(), "up v2") })
	if !strings.Contains(out.String(), "down v1\n") {
		t.Fatalf("v1 was not stopped gracefully:\n%s", out.String())
	}
	write("package main\n\nfunc main() {")
	eventually2("the failed build", func() bool { return strings.Contains(errOut.String(), "the app keeps running") })
	cancel()
	if c := <-code; c != 0 || !strings.Contains(out.String(), "down v2\n") {
		t.Fatalf("exit %d:\n%s%s", c, out.String(), errOut.String())
	}
}

// watchEvents runs watch on root and returns a function that reports whether
// a change arrived within wait.
func watchEvents(t *testing.T, root string, watch func(context.Context, string, chan<- struct{}) error) func(wait time.Duration) bool {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	changed := make(chan struct{}, 1)
	errs := make(chan error, 1)
	go func() { errs <- watch(ctx, root, changed) }()
	t.Cleanup(func() {
		cancel()
		if err := <-errs; err != nil {
			t.Errorf("watch: %v", err)
		}
	})
	return func(wait time.Duration) bool {
		select {
		case <-changed:
			return true
		case <-time.After(wait):
			return false
		}
	}
}

func TestDevWatchers(t *testing.T) {
	w, err := newWatchSet([]string{"svg"}, []string{"tmp"})
	if err != nil {
		t.Fatal(err)
	}
	for name, watch := range map[string]func(context.Context, string, chan<- struct{}) error{
		"notify": w.notify,
		"poll":   w.poll(10 * time.Millisecond),
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			write := func(rel string) {
				t.Helper()
				full := filepath.Join(root, filepath.FromSlash(rel))
				if err := os.MkdirAll(filepath.Dir(full), 0o750); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(full, []byte(rel+time.Now().String()), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			write("go.mod")
			write("old/keep.go")
			changed := watchEvents(t, root, watch)
			time.Sleep(50 * time.Millisecond) // the watcher is in place
			// Files dev ignores send nothing.
			for _, rel := range []string{"app.log", "tmp/x.go", ".git/x.go", "icon.gif"} {
				write(rel)
			}
			if changed(150 * time.Millisecond) {
				t.Fatal("an ignored file counted as a change")
			}
			for _, rel := range []string{"main.go", "logo.svg", "new/dir/x.go", ".env"} {
				write(rel)
				if !changed(2 * time.Second) {
					t.Fatalf("%s: no change", rel)
				}
				for changed(50 * time.Millisecond) { // drain the rest of this write
				}
			}
			// A file in a directory created since the watch started.
			write("new/dir/y.go")
			if !changed(2 * time.Second) {
				t.Fatal("new/dir/y.go: no change")
			}
			for changed(50 * time.Millisecond) {
			}
			if err := os.RemoveAll(filepath.Join(root, "old")); err != nil {
				t.Fatal(err)
			}
			if !changed(2 * time.Second) {
				t.Fatal("removing old/: no change")
			}
		})
	}
}
