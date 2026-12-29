package scaffold

import (
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
)

// CommandChannels are the values of make:command --with.
var CommandChannels = []string{"http", "cli", "mcp", "ws", "grpc"}

// MakeCommand describes the command origo make:command generates.
type MakeCommand struct {
	// Ref is <package dir>.<Func>, such as todos.Complete or internal/todos.Complete,
	// with the directory relative to the module root.
	Ref string
	// With lists the channels to bind it to, some of CommandChannels, and those of
	// DefaultChannels the app has when nil.
	With    []string
	Summary string
}

// Module is the Go module a generator writes into.
type Module struct {
	Root string // the directory of go.mod
	Path string // its module path
}

// FindModule finds the module that holds dir, looking up from it to go.mod.
func FindModule(dir string) (Module, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return Module{}, err
	}
	for d := abs; ; d = filepath.Dir(d) {
		data, err := os.ReadFile(filepath.Join(d, "go.mod")) //nolint:gosec // G304: the go.mod of the module the user runs origo in
		if err == nil {
			for line := range strings.Lines(string(data)) {
				if rest, ok := strings.CutPrefix(strings.TrimSpace(line), "module "); ok {
					return Module{Root: d, Path: strings.Trim(strings.TrimSpace(rest), `"`)}, nil
				}
			}
			return Module{}, fmt.Errorf("%s: no module line", filepath.Join(d, "go.mod"))
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return Module{}, err
		}
		if filepath.Dir(d) == d {
			return Module{}, fmt.Errorf("%s is not inside a Go module", abs)
		}
	}
}

// NewCommand plans a command and its parity test in m, relative to m.Root, and
// the registration to paste in routes.Register.
func NewCommand(m Module, mc MakeCommand) (*Plan, error) {
	t, err := resolveRef(m, mc.Ref, "the command is an exported Go function, such as Complete", "todos.Complete")
	if err != nil {
		return nil, err
	}
	dir, name, pkgName, base, declared := t.dir, t.name, t.pkg, path.Base(t.dir), t.declared
	c := Command{
		Package: pkgName, Import: m.Path + "/" + dir, Alias: pkgName != base,
		Func: name, Input: name + "Input", Output: name + "Output",
		Summary: mc.Summary, Example: true, NewPackage: t.isNew, Group: findGroup(m.Root), Auth: hasAuth(m.Root),
	}
	if c.Summary == "" {
		c.Summary = "does " + strings.Join(words(name), " ")
	}
	var clash []string
	for _, id := range []string{c.Func, c.Input, c.Output, "Test" + c.Func} {
		if declared[id] {
			clash = append(clash, id)
		}
	}
	if len(clash) > 0 {
		return nil, fmt.Errorf("%s already declares %s", dir, strings.Join(clash, ", "))
	}
	with, left := mc.With, false
	if with == nil {
		with, left = defaultChannels(m)
	}
	for _, ch := range with {
		switch ch {
		case "http":
			c.HTTP = "POST /" + Kebab(base) + "/" + Kebab(name)
		case "cli":
			c.CLI = Kebab(base) + " " + Kebab(name)
		case "mcp":
			c.MCP = Snake(base) + "_" + Snake(name)
		case "ws":
			c.WS = Camel(base) + "." + Camel(name)
		case "grpc":
			if lacksGRPC(m.Root) {
				return nil, errors.New("--with: App does not embed grpc.Services[App], which adds GRPC: run origo add grpc first")
			}
			c.GRPC = Snake(base) + ".v1." + Pascal(base) + "/" + name
		default:
			return nil, fmt.Errorf("--with: unknown %q, want some of %s", ch, strings.Join(CommandChannels, ","))
		}
	}
	p := &Plan{}
	if err := c.commandFiles(p, dir); err != nil {
		return nil, err
	}
	p.Next = fmt.Sprintf("Register it in routes.Register, importing %q:\n\n\t%s\n", c.Import, c.Bind())
	if p.After = c.authNote(); left {
		p.After += "The command line, which has no logged-in user, is left out: --with=http,cli binds it too.\n"
	}
	if p.After != "" {
		p.Next += "\n" + p.After
	}
	p.Registrations = []Registration{c.registration()}
	return p, nil
}

// defaultChannels are those of DefaultChannels that the app of m configures, or all of them
// when origo.Options is not where origo new puts it. With auth, a command that clients reach
// goes behind WithAuth, which refuses the command line, so CLI is left to --with, and
// reported.
func defaultChannels(m Module) (with []string, leftCLI bool) {
	_, src, err := newTree(m.Root).find("bootstrap", BootstrapOptions)
	if err != nil {
		return DefaultChannels, false
	}
	channels, err := optionsChannels(src)
	if err != nil || channels == nil {
		return DefaultChannels, false
	}
	with = slices.DeleteFunc(slices.Clone(DefaultChannels), func(ch string) bool { return !channels[ch] })
	if i := slices.Index(with, "cli"); i >= 0 && len(with) > 1 && hasAuth(m.Root) {
		return slices.Delete(with, i, i+1), true
	}
	return with, false
}

func cutLast(s, sep string) (string, string, bool) {
	i := strings.LastIndex(s, sep)
	if i < 0 {
		return s, "", false
	}
	return s[:i], s[i+len(sep):], true
}

// ref is a resolved <package dir>.<Name> argument of a generator.
type ref struct {
	dir, name, pkg string
	declared       map[string]bool
	// isNew is set when the directory holds no package yet: the generated file
	// starts it and carries its package comment.
	isNew bool
}

func (r ref) importPath(m Module) string { return m.Path + "/" + r.dir }
func (r ref) alias() bool                { return r.pkg != path.Base(r.dir) }

// resolveRef checks a <package dir>.<Name> argument, such as todos.Complete or
// internal/todos.Complete, and reads the package it names. want says what Name
// must be, example is a valid argument.
func resolveRef(m Module, arg, want, example string) (ref, error) {
	dir, name, ok := cutLast(arg, ".")
	if !ok || dir == "" {
		return ref{}, fmt.Errorf("%q: want <package>.<Name>, such as %s", arg, example)
	}
	if !token.IsIdentifier(name) || !token.IsExported(name) {
		return ref{}, fmt.Errorf("%q: %s", name, want)
	}
	if path.Clean(dir) != dir || path.IsAbs(dir) || dir == ".." || strings.HasPrefix(dir, "../") || strings.Contains(dir, `\`) {
		return ref{}, fmt.Errorf("%q: the package is a directory inside the module, such as todos or internal/todos", dir)
	}
	if dir == "." {
		return ref{}, fmt.Errorf("the module root holds package main, which cannot be imported: use a package, such as %s", example)
	}
	pkgName, declared, err := readPackage(filepath.Join(m.Root, filepath.FromSlash(dir)))
	if err != nil {
		return ref{}, err
	}
	isNew := pkgName == ""
	if isNew {
		pkgName = strings.ToLower(strings.NewReplacer("-", "", ".", "").Replace(path.Base(dir)))
		if !token.IsIdentifier(pkgName) {
			return ref{}, fmt.Errorf("%q: not a usable package name", path.Base(dir))
		}
	}
	if pkgName == "main" {
		return ref{}, fmt.Errorf("%s is package main, which cannot be imported", dir)
	}
	return ref{dir: dir, name: name, pkg: pkgName, declared: declared, isNew: isNew}, nil
}

// clash fails when the package already declares one of names.
func (r ref) clash(names ...string) error {
	var found []string
	for _, n := range names {
		if r.declared[n] {
			found = append(found, n)
		}
	}
	if len(found) > 0 {
		return fmt.Errorf("%s already declares %s", r.dir, strings.Join(found, ", "))
	}
	return nil
}

// readPackage returns the package name of the Go files in dir, without its
// tests, and every top-level name they and the tests declare. A missing dir has
// no name and no declarations.
func readPackage(dir string) (string, map[string]bool, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil, nil
	}
	if err != nil {
		return "", nil, err
	}
	name := ""
	declared := map[string]bool{}
	fset := token.NewFileSet()
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".go") {
			continue
		}
		f, err := parser.ParseFile(fset, filepath.Join(dir, e.Name()), nil, parser.SkipObjectResolution)
		if err != nil {
			return "", nil, err
		}
		if !strings.HasSuffix(e.Name(), "_test.go") && name == "" {
			name = f.Name.Name
		}
		for _, decl := range f.Decls {
			switch d := decl.(type) {
			case *ast.FuncDecl:
				if d.Recv == nil {
					declared[d.Name.Name] = true
				}
			case *ast.GenDecl:
				for _, spec := range d.Specs {
					switch s := spec.(type) {
					case *ast.TypeSpec:
						declared[s.Name.Name] = true
					case *ast.ValueSpec:
						for _, n := range s.Names {
							declared[n.Name] = true
						}
					}
				}
			}
		}
	}
	return name, declared, nil
}
