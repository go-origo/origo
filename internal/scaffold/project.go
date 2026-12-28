package scaffold

import (
	"cmp"
	"embed"
	"errors"
	"fmt"
	"go/build"
	"io/fs"
	"os"
	"path"
	"slices"
	"strconv"
	"strings"
	"text/template"
	"time"
)

//go:embed templates
var templateFS embed.FS

var templates = func() *template.Template {
	t := template.New("")
	err := fs.WalkDir(templateFS, "templates", func(name string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		body, err := templateFS.ReadFile(name)
		if err != nil {
			return err
		}
		_, err = t.New(strings.TrimPrefix(name, "templates/")).Parse(string(body))
		return err
	})
	if err != nil {
		panic(err)
	}
	return t
}()

// base are the features the templates of new write. The recipes add the others.
var base = []string{"http", "cli", "mcp", "ws", "cron", "db", "sqlite", "grpc"}

// DefaultChannels are the channels of origo new --minimal.
var DefaultChannels = []string{"http", "cli", "mcp"}

// Preset is what origo new adds without --with: a complete API that needs no server and no
// account. DATABASE_URL picks one of its two database drivers, SQLite at first.
var Preset = []string{"http", "cli", "db", "sqlite", "hash", "cache", "mail", "drive", "session", "auth"}

// Project describes the app origo new creates.
type Project struct {
	Name   string // the app's name: its directory, binary and APP_NAME
	Module string // the module path, Name by default
	// Version is the version of the origo modules go.mod requires.
	Version string
	// Replace, when set, is the directory of an origo checkout go.mod points
	// every origo module at.
	Replace string
	// With lists what to add, some of Features, and Preset when nil.
	With []string
	// Minimal, instead of With, is the example command on DefaultChannels and nothing else.
	Minimal bool
	Now     time.Time // the version of the first migration
}

type projectData struct {
	Project
	HTTP, CLI, MCP, WS, Cron, GRPC bool
	SQLite, PostgreSQL             bool
	Auth                           bool
	Hello                          Command
}

// DB reports whether the app has a database.
func (d projectData) DB() bool { return d.SQLite || d.PostgreSQL }

func (d projectData) Snake() string { return Snake(d.Name) }

// Drivers are the packages of database/ with the drivers of the app.
func (d projectData) Drivers() []string {
	var drivers []string
	if d.SQLite {
		drivers = append(drivers, "sqlite")
	}
	if d.PostgreSQL {
		drivers = append(drivers, "postgres")
	}
	return drivers
}

// ReplacePath is the directory of an origo module in the checkout of Replace.
func (d projectData) ReplacePath(sub string) string {
	return quotePath(strings.TrimRight(strings.ReplaceAll(d.Replace, `\`, "/"), "/") + sub)
}

// ChannelList is "HTTP, CLI and MCP".
func (d projectData) ChannelList() string {
	var names []string
	for _, c := range []struct {
		has  bool
		name string
	}{
		{d.HTTP, "HTTP"}, {d.CLI, "CLI"}, {d.MCP, "MCP"}, {d.WS, "WebSocket"}, {d.Cron, "cron"},
		{d.PostgreSQL && !d.SQLite, "PostgreSQL"}, {d.SQLite, "SQLite"}, {d.GRPC, "gRPC"},
	} {
		if c.has {
			names = append(names, c.name)
		}
	}
	if len(names) < 2 {
		return strings.Join(names, "")
	}
	return strings.Join(names[:len(names)-1], ", ") + " and " + names[len(names)-1]
}

// NewProject plans the files of a new app, relative to its directory, and the go commands
// that fetch its modules.
func NewProject(p Project) (*Plan, error) {
	if !validName(p.Name) {
		return nil, fmt.Errorf("%q: an app name starts with a letter and has only letters, digits, '-' and '_'", p.Name)
	}
	if p.Module == "" {
		switch {
		case slices.Contains([]string{"all", "cmd", "std", "tool", "work"}, p.Name):
			return nil, fmt.Errorf("%q is a word of the go command, so a module of that name cannot build: pass --module, such as example.com/%s", p.Name, p.Name)
		case stdPackage(p.Name):
			return nil, fmt.Errorf("%q is a package of the standard library, so a module of that name cannot build: pass --module, such as example.com/%s", p.Name, p.Name)
		}
		p.Module = p.Name
	}
	if err := validModule(p.Module); err != nil {
		return nil, err
	}
	switch {
	case p.Minimal && p.With != nil:
		return nil, errors.New("--minimal and --with: give one")
	case p.Minimal:
		p.With = DefaultChannels
	case p.With == nil:
		p.With = Preset
	}
	for _, f := range p.With {
		if !slices.Contains(Features, f) {
			return nil, fmt.Errorf("--with: unknown %q, want some of %s", f, strings.Join(Features, ","))
		}
	}
	want := withNeeds(p.With)
	if want["sqlite"] && !slices.Contains(p.With, "db") { // needed by a recipe, and there
		delete(want, "db")
	}
	d := projectData{
		Project: p, HTTP: want["http"], CLI: want["cli"], MCP: want["mcp"], WS: want["ws"], Cron: want["cron"], GRPC: want["grpc"],
		SQLite: want["sqlite"], PostgreSQL: want["db"], Auth: want["auth"],
	}
	if !d.HTTP && !d.CLI && !d.MCP && !d.GRPC {
		return nil, errors.New("--with: add at least one channel that runs commands: http, cli, mcp, ws or grpc")
	}
	switch {
	case p.Replace != "":
		d.Version = "v0.0.0"
	case p.Version == "" || p.Version == "(devel)" || strings.Contains(p.Version, "+"):
		// A build from a modified checkout is stamped vX.Y.Z-...+dirty, which no
		// go.mod accepts.
		return nil, fmt.Errorf("this origo is a development build (%s), so it cannot tell which origo version to require: pass --origo-version=vX.Y.Z, or --replace=<origo checkout>", cmp.Or(p.Version, "(devel)"))
	case !validVersion(p.Version):
		return nil, fmt.Errorf("--origo-version %q: want a module version, such as v0.3.0", p.Version)
	}
	d.Hello = Command{
		Package: "hello", Import: p.Module + "/hello", Func: "Greet", Input: "GreetInput", Output: "GreetOutput",
		Summary: "greets someone by name",
	}
	if d.HTTP {
		d.Hello.HTTP, d.Hello.Group = "POST /hello", apiGroup
	}
	if d.CLI {
		d.Hello.CLI = "hello"
	}
	if d.MCP {
		d.Hello.MCP = "hello"
	}
	if d.WS {
		d.Hello.WS = "hello"
	}
	if d.GRPC {
		d.Hello.GRPC = "hello.v1.Hello/Greet"
	}

	plan := &Plan{}
	files := []struct{ name, tmpl string }{
		{"go.mod", "new/go.mod.tmpl"},
		{"main.go", "new/main.go.tmpl"},
		{"app/app.go", "new/app.go.tmpl"},
		{"bootstrap/bootstrap.go", "new/bootstrap.go.tmpl"},
		{"config/origo.go", "new/config.go.tmpl"},
		{"routes/routes.go", "new/routes.go.tmpl"},
		{".env.example", "new/env.example.tmpl"},
		{".gitignore", "new/gitignore.tmpl"},
		{"Justfile", "new/Justfile.tmpl"},
		{"README.md", "new/README.md.tmpl"},
	}
	if d.DB() {
		files = append(files, struct{ name, tmpl string }{"app/migrations.go", "new/app_migrations.go.tmpl"},
			struct{ name, tmpl string }{"database/migrations/migrations.go", "new/migrations.go.tmpl"})
	}
	if d.SQLite {
		files = append(files, struct{ name, tmpl string }{storageIgnore.Path, storageIgnore.Name})
	}
	if !d.Minimal {
		files = append(files, struct{ name, tmpl string }{"AGENTS.md", "new/AGENTS.md.tmpl"}, struct{ name, tmpl string }{"CLAUDE.md", "new/CLAUDE.md.tmpl"})
	}
	for _, f := range files {
		body, err := render(f.tmpl, d)
		if err != nil {
			return nil, err
		}
		if err := plan.Add(f.name, body); err != nil {
			return nil, err
		}
	}
	d.Hello.NewPackage = true
	if err := d.Hello.commandFiles(plan, "hello"); err != nil {
		return nil, err
	}
	plan.Run = [][]string{{"mod", "tidy"}}
	plan.Next = "origo dev\n"
	if d.DB() {
		plan.Next = "origo dev --migrate\n"
	}
	if d.Auth {
		plan.Next += fmt.Sprintf("curl --json '{\"name\":\"Ada\",\"email\":\"ada@example.com\",\"password\":\"correct horse\"}' localhost:8080%s/register   # in another terminal\n", apiGroup.Prefix)
	}
	if slices.ContainsFunc(p.With, func(f string) bool { return !slices.Contains(base, f) || f == "db" || f == "sqlite" }) {
		if err := plan.add(p.Module, p.With, p.Now); err != nil {
			return nil, err
		}
	}
	return plan, nil
}

// add applies the recipes of features to the new app that p writes. They read an app from
// disk, so it is written to a temporary directory first.
func (p *Plan) add(module string, features []string, now time.Time) error {
	dir, err := os.MkdirTemp("", "origo-new-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	if err := p.Write(dir); err != nil {
		return err
	}
	added, err := NewAdd(Module{Root: dir, Path: module}, features, now)
	if err != nil {
		return err
	}
	if len(added.Manual) > 0 {
		return fmt.Errorf("scaffold: a new app lacks the place of a recipe: %s", strings.Join(added.Manual, "\n"))
	}
	for i, f := range p.Files {
		if at := slices.IndexFunc(added.Edits, func(e Edit) bool { return e.Path == f.Path }); at >= 0 {
			p.Files[i].Body = added.Edits[at].After
		}
	}
	p.Files = append(p.Files, added.Files...)
	if len(added.Run) > 0 {
		p.Run = added.Run
	}
	return nil
}

// validVersion accepts vMAJOR.MINOR.PATCH with an optional -prerelease, which
// covers tags and pseudo-versions.
func validVersion(v string) bool {
	core, pre, hasPre := strings.Cut(strings.TrimPrefix(v, "v"), "-")
	if !strings.HasPrefix(v, "v") || hasPre && (pre == "" || !moduleChars(pre)) {
		return false
	}
	parts := strings.Split(core, ".")
	if len(parts) != 3 {
		return false
	}
	for _, n := range parts {
		if n == "" || len(n) > 1 && n[0] == '0' || strings.Trim(n, "0123456789") != "" {
			return false
		}
	}
	return true
}

// stdPackage reports whether a module path of one element would collide with a
// package of the standard library, whose dotless paths the go command also
// resolves in GOROOT.
func stdPackage(name string) bool {
	p, err := build.Default.Import(name, "", build.FindOnly)
	return err == nil && p.Goroot
}

func validName(s string) bool {
	if s == "" || !isLetter(s[0]) {
		return false
	}
	for i := range len(s) {
		if c := s[i]; !isLetter(c) && !isDigit(c) && c != '-' && c != '_' {
			return false
		}
	}
	return true
}

func isLetter(c byte) bool { return 'a' <= c && c <= 'z' || 'A' <= c && c <= 'Z' }

func isDigit(c byte) bool { return '0' <= c && c <= '9' }

// validModule accepts the module paths go mod init accepts in practice; the go
// command checks the rest when it loads go.mod.
func validModule(m string) error {
	for elem := range strings.SplitSeq(m, "/") {
		if elem == "" || elem == "." || elem == ".." || strings.HasPrefix(elem, "-") || !moduleChars(elem) {
			return fmt.Errorf("--module %q: not a module path", m)
		}
	}
	if path.Clean(m) != m {
		return fmt.Errorf("--module %q: not a module path", m)
	}
	return nil
}

func moduleChars(elem string) bool {
	for i := range len(elem) {
		if c := elem[i]; !isLetter(c) && !isDigit(c) && strings.IndexByte("-._~+", c) < 0 {
			return false
		}
	}
	return true
}

// quotePath writes a directory for a go.mod replace: quoted when it needs to be.
func quotePath(dir string) string {
	dir = strings.ReplaceAll(dir, `\`, "/")
	if strings.ContainsAny(dir, " \t\"'`()") {
		return strconv.Quote(dir)
	}
	return dir
}
