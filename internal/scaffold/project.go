package scaffold

import (
	"cmp"
	"embed"
	"errors"
	"fmt"
	"go/build"
	"io/fs"
	"path"
	"slices"
	"strconv"
	"strings"
	"text/template"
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

// Channels are the values of origo new --with, in the order they are listed. db is
// the database module on PostgreSQL, sqlite the same module on SQLite.
var Channels = []string{"http", "cli", "mcp", "ws", "cron", "db", "sqlite", "grpc"}

// DefaultChannels is what origo new uses without --with.
var DefaultChannels = []string{"http", "cli", "mcp"}

// Project describes the app origo new creates.
type Project struct {
	Name   string // the app's name: its directory, binary and APP_NAME
	Module string // the module path, Name by default
	// Version is the version of the origo modules go.mod requires.
	Version string
	// Replace, when set, is the directory of an origo checkout go.mod points
	// every origo module at.
	Replace string
	With    []string
}

type projectData struct {
	Project
	HTTP, CLI, MCP, WS, Cron, DB, GRPC bool
	SQLite                             bool // the driver of DB, instead of PostgreSQL
	Hello                              Command
}

func (d projectData) Snake() string { return Snake(d.Name) }

// Driver is the package of database/ with the driver of DB.
func (d projectData) Driver() string {
	if d.SQLite {
		return "sqlite"
	}
	return "postgres"
}

// ReplacePath is the directory of an origo module in the checkout of Replace.
func (d projectData) ReplacePath(sub string) string {
	return quotePath(strings.TrimRight(strings.ReplaceAll(d.Replace, `\`, "/"), "/") + sub)
}

// ChannelList is "HTTP, CLI and MCP".
func (d projectData) ChannelList() string {
	var names []string
	for _, ch := range d.With {
		names = append(names, map[string]string{"http": "HTTP", "cli": "CLI", "mcp": "MCP", "ws": "WebSocket", "cron": "cron", "db": "PostgreSQL", "sqlite": "SQLite", "grpc": "gRPC"}[ch])
	}
	if len(names) < 2 {
		return strings.Join(names, "")
	}
	return strings.Join(names[:len(names)-1], ", ") + " and " + names[len(names)-1]
}

// NewProject plans the files of a new app, relative to its directory.
func NewProject(p Project) (*Plan, error) {
	if !validName(p.Name) {
		return nil, fmt.Errorf("%q: an app name starts with a letter and has only letters, digits, '-' and '_'", p.Name)
	}
	if p.Module == "" {
		if stdPackage(p.Name) {
			return nil, fmt.Errorf("%q is a package of the standard library, so a module of that name cannot build: pass --module, such as example.com/%s", p.Name, p.Name)
		}
		p.Module = p.Name
	}
	if err := validModule(p.Module); err != nil {
		return nil, err
	}
	if p.With == nil {
		p.With = DefaultChannels
	}
	d := projectData{Project: p}
	for _, ch := range p.With {
		switch ch {
		case "http":
			d.HTTP = true
		case "cli":
			d.CLI = true
		case "mcp":
			d.MCP = true
		case "ws":
			d.WS = true
		case "cron":
			d.Cron = true
		case "db":
			d.DB = true
		case "sqlite":
			d.DB, d.SQLite = true, true
		case "grpc":
			d.GRPC = true
		default:
			return nil, fmt.Errorf("--with: unknown %q, want some of %s", ch, strings.Join(Channels, ","))
		}
	}
	if d.DB && !d.CLI {
		// migrate's commands are CLI-only.
		d.CLI = true
	}
	if d.WS && !d.HTTP {
		// WebSocket is served by the web server.
		d.HTTP = true
	}
	d.With = slices.DeleteFunc(slices.Clone(Channels), func(ch string) bool {
		return !map[string]bool{"http": d.HTTP, "cli": d.CLI, "mcp": d.MCP, "ws": d.WS, "cron": d.Cron, "db": d.DB && !d.SQLite, "sqlite": d.SQLite, "grpc": d.GRPC}[ch]
	})
	if !d.HTTP && !d.CLI && !d.MCP && !d.WS && !d.GRPC {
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
	if d.DB {
		files = append(files, struct{ name, tmpl string }{"app/migrations.go", "new/app_migrations.go.tmpl"},
			struct{ name, tmpl string }{"database/migrations/migrations.go", "new/migrations.go.tmpl"})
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
	plan.Next = "go mod tidy\norigo dev\n"
	return plan, nil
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
