package scaffold

import (
	"bytes"
	"errors"
	"fmt"
	"go/ast"
	"go/format"
	"go/parser"
	"go/token"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"unicode"
)

// Anchor is a place in an app laid out by origo new where a generator's
// registration goes.
type Anchor int

const (
	// RoutesRegister is the body of func Register, in the routes package.
	RoutesRegister Anchor = iota + 1
	// MigrationsAll is the composite literal of var All, in the migrations package.
	MigrationsAll
	// BootstrapModels is the literal assigned to <cfg>.Models, in the bootstrap package.
	BootstrapModels
	// ConfigOrigo is the origo.Config{...} literal, in the config package.
	ConfigOrigo
)

func (a Anchor) String() string {
	switch a {
	case RoutesRegister:
		return "func Register"
	case MigrationsAll:
		return "var All"
	case BootstrapModels:
		return "the c.Models = []db.Model{...} assignment"
	case ConfigOrigo:
		return "an origo.Config{...} literal"
	}
	return "unknown anchor"
}

// Import is an import a registration needs: Name is its alias, or empty.
type Import struct {
	Name, Path string
}

// Registration is one line of generated code that belongs in an existing file
// of the app: the same text the generator prints as its next step.
type Registration struct {
	Dir     string // the package directory, relative to the module root
	Anchor  Anchor
	Entry   string // a statement in a function body, or an element of a literal
	Imports []Import
}

// Edit is an existing file that Write rewrites: Before is the content it was
// planned from, so Write refuses a file that changed since.
type Edit struct {
	Path          string
	Before, After []byte
	// Lines are the entries the edit inserts, for Print.
	Lines []string
}

// Register turns p's registrations into edits of the files under root that
// hold their anchors. It fails, planning no edit, when an anchor is missing,
// found twice or not the shape origo new writes, or when an import would
// clash with one of the file's; the printed next step still works then. An
// entry the file already holds is skipped, so running a generator twice
// changes nothing the second time.
func (p *Plan) Register(root string) error {
	type pending struct {
		path string
		src  []byte
		regs []Registration
	}
	var files []*pending
	byPath := map[string]*pending{}
	var errs []error
	for _, r := range p.Registrations {
		name, src, err := findAnchor(root, r.Dir, r.Anchor)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		f := byPath[name]
		if f == nil {
			f = &pending{path: name, src: src}
			byPath[name] = f
			files = append(files, f)
		}
		f.regs = append(f.regs, r)
	}
	if err := errors.Join(errs...); err != nil {
		return fmt.Errorf("--register: %w", err)
	}
	var edits []Edit
	for _, f := range files {
		after, lines, err := insert(f.path, f.src, f.regs)
		if err != nil {
			return fmt.Errorf("--register: %w", err)
		}
		if len(lines) > 0 {
			edits = append(edits, Edit{Path: f.path, Before: f.src, After: after, Lines: lines})
		}
	}
	p.Edits = edits
	return nil
}

// findAnchor returns the file of the package in dir that declares anchor.
func findAnchor(root, dir string, anchor Anchor) (string, []byte, error) {
	entries, err := os.ReadDir(filepath.Join(root, filepath.FromSlash(dir)))
	if err != nil {
		return "", nil, fmt.Errorf("%s: no package directory to register in", dir)
	}
	var found []string
	var src []byte
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".go") || strings.HasSuffix(e.Name(), "_test.go") {
			continue
		}
		name := dir + "/" + e.Name()
		b, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(name))) //nolint:gosec // G304: a source file of the user's project, under the module root
		if err != nil {
			return "", nil, err
		}
		f, err := parser.ParseFile(token.NewFileSet(), name, b, parser.SkipObjectResolution)
		if err != nil {
			return "", nil, err
		}
		if n, _ := anchorNodes(f, anchor); n > 0 {
			found = append(found, name)
			src = b
		}
	}
	switch len(found) {
	case 0:
		return "", nil, fmt.Errorf("%s declares no %s", dir, anchor)
	case 1:
		return found[0], src, nil
	}
	return "", nil, fmt.Errorf("%s declares %s in %s", dir, anchor, strings.Join(found, " and "))
}

// anchorNodes counts the anchors of f and returns the closing brace of the
// only one.
func anchorNodes(f *ast.File, anchor Anchor) (int, token.Pos) {
	var n int
	var rbrace token.Pos
	switch anchor {
	case RoutesRegister:
		for _, d := range f.Decls {
			if fn, ok := d.(*ast.FuncDecl); ok && fn.Recv == nil && fn.Name.Name == "Register" && fn.Body != nil {
				n, rbrace = n+1, fn.Body.Rbrace
			}
		}
	case MigrationsAll:
		for _, d := range f.Decls {
			g, ok := d.(*ast.GenDecl)
			if !ok || g.Tok != token.VAR {
				continue
			}
			for _, s := range g.Specs {
				vs := s.(*ast.ValueSpec)
				for i, id := range vs.Names {
					if id.Name != "All" || i >= len(vs.Values) {
						continue
					}
					if lit, ok := vs.Values[i].(*ast.CompositeLit); ok {
						n, rbrace = n+1, lit.Rbrace
					}
				}
			}
		}
	case ConfigOrigo:
		ast.Inspect(f, func(node ast.Node) bool {
			if lit := configLit(node); lit != nil {
				n, rbrace = n+1, lit.Rbrace
			}
			return true
		})
	case BootstrapModels:
		ast.Inspect(f, func(node ast.Node) bool {
			as, ok := node.(*ast.AssignStmt)
			if !ok || len(as.Lhs) != 1 || len(as.Rhs) != 1 {
				return true
			}
			sel, ok := as.Lhs[0].(*ast.SelectorExpr)
			if !ok || sel.Sel.Name != "Models" {
				return true
			}
			if lit, ok := as.Rhs[0].(*ast.CompositeLit); ok {
				n, rbrace = n+1, lit.Rbrace
			}
			return true
		})
	}
	return n, rbrace
}

// configLit returns node when it is an origo.Config{...} literal.
func configLit(node ast.Node) *ast.CompositeLit {
	lit, ok := node.(*ast.CompositeLit)
	if !ok {
		return nil
	}
	sel, ok := lit.Type.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != "Config" {
		return nil
	}
	if x, ok := sel.X.(*ast.Ident); !ok || x.Name != "origo" {
		return nil
	}
	return lit
}

// insert adds regs to src, the file name: each entry before the closing brace
// of its anchor, each import it lacks into the import block. It returns the
// formatted file and the entries it added.
func insert(name string, src []byte, regs []Registration) ([]byte, []string, error) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, name, src, parser.ParseComments|parser.SkipObjectResolution)
	if err != nil {
		return nil, nil, err
	}
	type at struct {
		off  int
		text string
	}
	var ins []at
	var lines []string
	imports := map[string]string{} // name -> path, the file's and the added ones
	for _, spec := range f.Imports {
		p, _ := strconv.Unquote(spec.Path.Value)
		imports[importName(spec.Name, p)] = p
	}
	var added []Import
	for _, r := range regs {
		n, rbrace := anchorNodes(f, r.Anchor)
		if n != 1 {
			return nil, nil, fmt.Errorf("%s: %d of %s", name, n, r.Anchor)
		}
		if bytes.Contains(squash(src), squash([]byte(r.Entry))) {
			continue
		}
		for _, im := range r.Imports {
			key := importName(nil, im.Path)
			if im.Name != "" {
				key = im.Name
			}
			switch have, ok := imports[key]; {
			case ok && have == im.Path:
				continue
			case ok:
				return nil, nil, fmt.Errorf("%s: %s already names %q, so %q cannot be imported as %s", name, key, have, im.Path, key)
			}
			imports[key] = im.Path
			added = append(added, im)
		}
		text := r.Entry
		if r.Anchor != RoutesRegister {
			text += ","
		}
		ins = append(ins, at{fset.Position(rbrace).Offset, "\n" + text + "\n"})
		lines = append(lines, text)
	}
	if len(lines) == 0 {
		return src, nil, nil
	}
	if len(added) > 0 && len(f.Imports) == 0 {
		return nil, nil, fmt.Errorf("%s: no import block to add imports to", name)
	}
	for _, im := range added {
		// Next to the import whose path shares the most leading elements, so the
		// new one joins its group (standard library, framework or the app's own).
		best := f.Imports[0]
		for _, spec := range f.Imports[1:] {
			if p, _ := strconv.Unquote(spec.Path.Value); shared(p, im.Path) > shared(unquote(best.Path.Value), im.Path) {
				best = spec
			}
		}
		text := strconv.Quote(im.Path)
		if im.Name != "" {
			text = im.Name + " " + text
		}
		if !grouped(f, best) {
			text = "import " + text
		}
		text = "\n" + text
		ins = append(ins, at{fset.Position(best.End()).Offset, text})
	}
	// Later offsets first, so earlier ones stay valid; entries at one brace
	// keep their order.
	slices.SortStableFunc(ins, func(a, b at) int { return b.off - a.off })
	out := slices.Clone(src)
	for i := 0; i < len(ins); {
		j := i
		var text string
		for ; j < len(ins) && ins[j].off == ins[i].off; j++ {
			text += ins[j].text
		}
		out = slices.Insert(out, ins[i].off, []byte(text)...)
		i = j
	}
	formatted, err := format.Source(out)
	if err != nil {
		return nil, nil, fmt.Errorf("%s: the registration does not fit: %w", name, err)
	}
	return formatted, lines, nil
}

// grouped reports whether spec is inside an import ( ... ) block.
func grouped(f *ast.File, spec *ast.ImportSpec) bool {
	for _, d := range f.Decls {
		if g, ok := d.(*ast.GenDecl); ok && g.Tok == token.IMPORT && slices.Contains(g.Specs, ast.Spec(spec)) {
			return g.Lparen.IsValid()
		}
	}
	return false
}

// shared counts the leading path elements a and b have in common.
func shared(a, b string) int {
	as, bs := strings.Split(a, "/"), strings.Split(b, "/")
	n := 0
	for n < len(as) && n < len(bs) && as[n] == bs[n] {
		n++
	}
	return n
}

func unquote(s string) string {
	u, _ := strconv.Unquote(s)
	return u
}

// importName is the name an import declares: its alias, or the last element
// of its path.
func importName(alias *ast.Ident, p string) string {
	if alias != nil {
		return alias.Name
	}
	return path.Base(p)
}

// squash drops white space, so an entry already in the file is found however
// it was formatted.
func squash(b []byte) []byte {
	return bytes.Map(func(r rune) rune {
		if unicode.IsSpace(r) {
			return -1
		}
		return r
	}, b)
}
