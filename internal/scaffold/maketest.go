package scaffold

import (
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

// TestChannels are the values of make:test --channels: those origotest drives
// besides Call.
var TestChannels = []string{"http", "cli", "mcp"}

// MakeTest describes the test origo make:test generates for an existing command.
type MakeTest struct {
	Ref string // <package dir>.<Func>, such as todos.Complete
	// Channels the test binds the command to, besides Call; nil is all of
	// TestChannels, empty is Call only.
	Channels []string
}

// testData is the data of command/test.go.tmpl.
type testData struct {
	Command
	In, Out        string   // the input and output (or item) types, qualified
	Imports        []string // the imports the types need, as import specs
	HTTP, CLI, MCP bool
}

// NewTest plans a parity test, <dir>/<func>_test.go, for the command or stream
// command Func the package already declares.
func NewTest(m Module, mt MakeTest) (*Plan, error) {
	channels := mt.Channels
	if channels == nil {
		channels = TestChannels
	}
	for _, ch := range channels {
		if !slices.Contains(TestChannels, ch) {
			return nil, fmt.Errorf("--channels: unknown %q, want some of %s", ch, strings.Join(TestChannels, ","))
		}
	}
	r, err := resolveRef(m, mt.Ref, "the command is an exported Go function, such as Complete", "todos.Complete")
	if err != nil {
		return nil, err
	}
	if r.isNew {
		return nil, fmt.Errorf("%s holds no package: write the command first, with origo make:command %s", r.dir, mt.Ref)
	}
	if err := r.clash("Test" + r.name); err != nil {
		return nil, err
	}
	d := testData{Command: Command{
		Package: r.pkg, Import: r.importPath(m), Alias: r.alias(), Func: r.name,
		Summary: strings.Join(words(r.name), " "), Group: findGroup(m.Root),
	}}
	if err := d.readSignature(filepath.Join(m.Root, filepath.FromSlash(r.dir))); err != nil {
		return nil, err
	}
	base := path.Base(r.dir)
	for _, ch := range channels {
		switch ch {
		case "http":
			d.HTTP, d.Command.HTTP = true, "POST /"+Kebab(base)+"/"+Kebab(r.name)
		case "cli":
			d.CLI, d.Command.CLI = true, Kebab(base)+" "+Kebab(r.name)
		case "mcp":
			d.MCP, d.Command.MCP = true, Snake(base)+"_"+Snake(r.name)
		}
	}
	body, err := render("command/test.go.tmpl", d)
	if err != nil {
		return nil, err
	}
	p := &Plan{}
	if err := p.Add(r.dir+"/"+Snake(r.name)+"_test.go", body); err != nil {
		return nil, err
	}
	p.Next = fmt.Sprintf("Replace the zero input with the cases to test, then run:\n\n\tgo test ./%s -run Test%s\n", r.dir, r.name)
	return p, nil
}

// readSignature finds func Func in the package in dir and reads its input and
// output types, qualified for the external test package.
func (d *testData) readSignature(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	fset := token.NewFileSet()
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".go") || strings.HasSuffix(e.Name(), "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, filepath.Join(dir, e.Name()), nil, parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		for _, decl := range f.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Recv != nil || fn.Name.Name != d.Func {
				continue
			}
			return d.signature(f, fn)
		}
	}
	return fmt.Errorf("%s declares no func %s", d.Import, d.Func)
}

var errSignature = errors.New("want func(context.Context, In) (Out, Failures) or, for a stream, func(context.Context, In, *core.Stream[T]) Failures")

func (d *testData) signature(f *ast.File, fn *ast.FuncDecl) error {
	params := fieldTypes(fn.Type.Params)
	results := fieldTypes(fn.Type.Results)
	if fn.Type.TypeParams != nil {
		return fmt.Errorf("%s is generic: %w", d.Func, errSignature)
	}
	q := qualifier{file: f, pkg: d.Package}
	var err error
	switch {
	case len(params) == 2 && len(results) == 2:
		d.In, err = q.expr(params[1])
		if err == nil {
			d.Out, err = q.expr(results[0])
		}
	case len(params) == 3 && len(results) == 1:
		item, ok := streamItem(params[2])
		if !ok {
			return fmt.Errorf("%s: %w", d.Func, errSignature)
		}
		d.Stream = true
		d.In, err = q.expr(params[1])
		if err == nil {
			d.Out, err = q.expr(item)
		}
	default:
		return fmt.Errorf("%s: %w", d.Func, errSignature)
	}
	if err != nil {
		return fmt.Errorf("%s: %w", d.Func, err)
	}
	d.Imports = q.imports
	return nil
}

// fieldTypes lists the type of each parameter, once per name.
func fieldTypes(fl *ast.FieldList) []ast.Expr {
	if fl == nil {
		return nil
	}
	var out []ast.Expr
	for _, f := range fl.List {
		for range max(1, len(f.Names)) {
			out = append(out, f.Type)
		}
	}
	return out
}

// streamItem returns T of *core.Stream[T].
func streamItem(e ast.Expr) (ast.Expr, bool) {
	star, ok := e.(*ast.StarExpr)
	if !ok {
		return nil, false
	}
	idx, ok := star.X.(*ast.IndexExpr)
	if !ok {
		return nil, false
	}
	if sel, ok := idx.X.(*ast.SelectorExpr); !ok || sel.Sel.Name != "Stream" {
		return nil, false
	}
	return idx.Index, true
}

// qualifier writes a type of the command's package as the external test
// package sees it, and collects the imports it needs.
type qualifier struct {
	file    *ast.File
	pkg     string
	imports []string
}

// fixedImports are the names the test template imports itself.
var fixedImports = map[string]string{
	"testing": "testing", "origo": "github.com/go-origo/origo", "cli": "github.com/go-origo/origo/cli",
	"core": "github.com/go-origo/origo/core", "mcp": "github.com/go-origo/origo/mcp",
	"origotest": "github.com/go-origo/origo/testing", "web": "github.com/go-origo/origo/web",
}

func (q *qualifier) expr(e ast.Expr) (string, error) {
	switch t := e.(type) {
	case *ast.Ident:
		if token.IsExported(t.Name) {
			return q.pkg + "." + t.Name, nil
		}
		if slices.Contains(predeclared, t.Name) {
			return t.Name, nil
		}
		return "", fmt.Errorf("type %s is unexported, so a test outside the package cannot name it", t.Name)
	case *ast.SelectorExpr:
		x, ok := t.X.(*ast.Ident)
		if !ok {
			break
		}
		if err := q.use(x.Name); err != nil {
			return "", err
		}
		return x.Name + "." + t.Sel.Name, nil
	case *ast.StarExpr:
		s, err := q.expr(t.X)
		return "*" + s, err
	case *ast.ArrayType:
		if t.Len != nil {
			break
		}
		s, err := q.expr(t.Elt)
		return "[]" + s, err
	case *ast.MapType:
		k, err := q.expr(t.Key)
		if err != nil {
			return "", err
		}
		v, err := q.expr(t.Value)
		return "map[" + k + "]" + v, err
	case *ast.IndexExpr:
		x, err := q.expr(t.X)
		if err != nil {
			return "", err
		}
		i, err := q.expr(t.Index)
		return x + "[" + i + "]", err
	}
	return "", errors.New("a type origo make:test cannot write: write its test by hand")
}

// use records the import of the file named name.
func (q *qualifier) use(name string) error {
	for _, spec := range q.file.Imports {
		p, _ := strconv.Unquote(spec.Path.Value)
		if importName(spec.Name, p) != name {
			continue
		}
		if fixed, ok := fixedImports[name]; ok {
			if fixed != p {
				return fmt.Errorf("the test imports %q as %s, which the command's file names %q", fixed, name, p)
			}
			return nil
		}
		s := strconv.Quote(p)
		if spec.Name != nil || path.Base(p) != name {
			s = name + " " + s
		}
		if !slices.Contains(q.imports, s) {
			q.imports = append(q.imports, s)
		}
		return nil
	}
	return fmt.Errorf("%s is not an import of the command's file", name)
}

var predeclared = []string{
	"any", "bool", "byte", "complex64", "complex128", "error", "float32", "float64",
	"int", "int8", "int16", "int32", "int64", "rune", "string",
	"uint", "uint8", "uint16", "uint32", "uint64", "uintptr",
}
