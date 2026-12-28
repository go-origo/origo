package scaffold

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"go/ast"
	"go/format"
	"go/parser"
	"go/scanner"
	"go/token"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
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
	// ConfigOrigo is the origo.Config{...} literal, in the config package. An entry whose
	// field the literal already sets is there.
	ConfigOrigo
	// ConfigChannels is the Channels field of that literal, which the first entry adds.
	ConfigChannels
	// AppFields is the App struct, in the app package: an entry is an embedded field, after
	// core.Core[App].
	AppFields
	// BootstrapApp is the App field of the origo.Options[app.App] literal, in the bootstrap
	// package, which the first entry adds. An entry sets a field of app.App.
	BootstrapApp
	// BootstrapConfigure is the body of the Configure function of that literal.
	BootstrapConfigure
	// BootstrapDrivers is, in that body, the Drivers field of the config of the package
	// Registration.Of, which the first entry sets. An entry is a driver.
	BootstrapDrivers
	// BootstrapImport is the import block of that file, for a package that only has to be
	// linked in. The registration has no entry.
	BootstrapImport
)

func (a Anchor) String() string {
	switch a {
	case RoutesRegister:
		return "func Register"
	case MigrationsAll:
		return "var All"
	case BootstrapModels:
		return "c.Models = []db.Model{...} assignment"
	case ConfigOrigo, ConfigChannels:
		return "origo.Config{...} literal"
	case AppFields:
		return "struct App that embeds core.Core[App]"
	case BootstrapApp, BootstrapImport:
		return "origo.Options[app.App]{...} literal"
	case BootstrapConfigure, BootstrapDrivers:
		return "Configure: func(cfg *origo.Config, env *origo.Env) {...} in an origo.Options[app.App]{...} literal"
	}
	return "unknown anchor"
}

// Import is an import a registration needs: Name is its alias, or empty.
type Import struct {
	Name, Path string
	// Comment follows a blank import, to say what it is for.
	Comment string
}

func (im Import) String() string {
	s := strconv.Quote(im.Path)
	if im.Name != "" {
		s = im.Name + " " + s
	}
	if im.Comment != "" {
		s += " // " + im.Comment
	}
	return s
}

// Registration is one line of generated code that belongs in an existing file
// of the app: the same text the generator prints as its next step.
type Registration struct {
	Dir     string // the package directory, relative to the module root
	Anchor  Anchor
	Entry   string // a statement in a function body, or an element of a literal
	Imports []Import
	// Of is the import path of the package whose Config BootstrapDrivers changes.
	Of string
	// Unless lists what only the entry refers to, as references spells it: a file that
	// refers to one of them already has the entry, however it is written.
	Unless []string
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
	t := newTree(root)
	var errs []error
	for _, r := range p.Registrations {
		if err := t.register(r); err != nil {
			errs = append(errs, err)
		}
	}
	if err := errors.Join(errs...); err != nil {
		return fmt.Errorf("--register: %w", err)
	}
	p.Edits = t.edits()
	return nil
}

// tree is the files of an app with the changes a plan makes to them, so that a
// registration sees the ones before it.
type tree struct {
	root    string
	planned map[string]*plannedFile
}

type plannedFile struct {
	before []byte // on disk, nil for a new file
	after  []byte
	isNew  bool
	mode   fs.FileMode
	lines  []string
}

func newTree(root string) *tree { return &tree{root: root, planned: map[string]*plannedFile{}} }

// read returns name as the plan leaves it.
func (t *tree) read(name string) ([]byte, error) {
	if f := t.planned[name]; f != nil {
		return f.after, nil
	}
	return os.ReadFile(filepath.Join(t.root, filepath.FromSlash(name)))
}

// create plans a new file.
func (t *tree) create(name string, body []byte, mode fs.FileMode) {
	t.planned[name] = &plannedFile{after: body, isNew: true, mode: mode}
}

// change plans the new content of name, which gains lines.
func (t *tree) change(name string, body []byte, lines ...string) error {
	f := t.planned[name]
	if f == nil {
		before, err := t.read(name)
		if err != nil {
			return err
		}
		f = &plannedFile{before: before}
		t.planned[name] = f
	}
	f.after, f.lines = body, append(f.lines, lines...)
	return nil
}

// lines counts the lines the files gain.
func (t *tree) lines() int {
	n := 0
	for _, f := range t.planned {
		n += len(f.lines)
	}
	return n
}

func (t *tree) edits() []Edit {
	var out []Edit
	for _, name := range slices.Sorted(maps.Keys(t.planned)) {
		if f := t.planned[name]; !f.isNew {
			out = append(out, Edit{Path: name, Before: f.before, After: f.after, Lines: f.lines})
		}
	}
	return out
}

func (t *tree) files() []File {
	var out []File
	for _, name := range slices.Sorted(maps.Keys(t.planned)) {
		if f := t.planned[name]; f.isNew {
			out = append(out, File{Path: name, Body: f.after, Mode: f.mode})
		}
	}
	return out
}

// goFiles lists the Go files of the package in dir, without its tests.
func (t *tree) goFiles(dir string) ([]string, error) {
	names := map[string]bool{}
	entries, err := os.ReadDir(filepath.Join(t.root, filepath.FromSlash(dir)))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	for _, e := range entries {
		if !e.IsDir() {
			names[dir+"/"+e.Name()] = true
		}
	}
	for name := range t.planned {
		if path.Dir(name) == dir {
			names[name] = true
		}
	}
	maps.DeleteFunc(names, func(name string, _ bool) bool {
		return !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go")
	})
	return slices.Sorted(maps.Keys(names)), nil
}

// register plans r. It changes nothing when the entry is there or on an error.
func (t *tree) register(r Registration) error {
	name, src, err := t.find(r.Dir, r.Anchor)
	if err != nil {
		return err
	}
	after, line, err := insert(name, src, r)
	if err != nil || line == "" {
		return err
	}
	return t.change(name, after, line)
}

// find returns the file of the package in dir that declares anchor.
func (t *tree) find(dir string, anchor Anchor) (string, []byte, error) {
	names, err := t.goFiles(dir)
	if err != nil {
		return "", nil, err
	}
	if len(names) == 0 {
		return "", nil, fmt.Errorf("%s: no package directory to register in", dir)
	}
	var found []string
	var src []byte
	for _, name := range names {
		b, err := t.read(name)
		if err != nil {
			return "", nil, err
		}
		f, err := parser.ParseFile(token.NewFileSet(), name, b, parser.SkipObjectResolution)
		if err != nil {
			return "", nil, err
		}
		if len(anchorNodes(f, anchor)) > 0 {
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

// anchorNodes returns the anchors of f: a function, a struct or a literal.
func anchorNodes(f *ast.File, anchor Anchor) []ast.Node {
	var nodes []ast.Node
	switch anchor {
	case RoutesRegister:
		for _, d := range f.Decls {
			if fn, ok := d.(*ast.FuncDecl); ok && fn.Recv == nil && fn.Name.Name == "Register" && fn.Body != nil {
				nodes = append(nodes, fn)
			}
		}
	case MigrationsAll, AppFields:
		for _, d := range f.Decls {
			g, ok := d.(*ast.GenDecl)
			if !ok {
				continue
			}
			for _, s := range g.Specs {
				switch s := s.(type) {
				case *ast.ValueSpec:
					for i, id := range s.Names {
						if anchor != MigrationsAll || g.Tok != token.VAR || id.Name != "All" || i >= len(s.Values) {
							continue
						}
						if lit, ok := s.Values[i].(*ast.CompositeLit); ok {
							nodes = append(nodes, lit)
						}
					}
				case *ast.TypeSpec:
					if st, ok := s.Type.(*ast.StructType); ok && anchor == AppFields && s.Name.Name == "App" && coreField(st) != nil {
						nodes = append(nodes, st)
					}
				}
			}
		}
	case ConfigOrigo, ConfigChannels:
		ast.Inspect(f, func(node ast.Node) bool {
			if lit := configLit(node); lit != nil {
				nodes = append(nodes, lit)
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
				nodes = append(nodes, lit)
			}
			return true
		})
	case BootstrapApp, BootstrapConfigure, BootstrapDrivers, BootstrapImport:
		ast.Inspect(f, func(node ast.Node) bool {
			lit := optionsLit(node)
			if lit == nil {
				return true
			}
			if anchor == BootstrapApp || anchor == BootstrapImport {
				nodes = append(nodes, lit)
			} else if kv := setField(lit, "Configure"); kv != nil {
				if fn, ok := kv.Value.(*ast.FuncLit); ok {
					nodes = append(nodes, fn)
				}
			}
			return true
		})
	}
	return nodes
}

// coreField returns the field of st that embeds core.Core[App].
func coreField(st *ast.StructType) *ast.Field {
	for _, fd := range st.Fields.List {
		if ix, ok := fd.Type.(*ast.IndexExpr); ok && len(fd.Names) == 0 && isSel(ix.X, "core", "Core") {
			return fd
		}
	}
	return nil
}

// isSel reports whether e is pkg.name.
func isSel(e ast.Expr, pkg, name string) bool {
	sel, ok := e.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != name {
		return false
	}
	x, ok := sel.X.(*ast.Ident)
	return ok && x.Name == pkg
}

// optionsLit returns node when it is an origo.Options[app.App]{...} literal.
func optionsLit(node ast.Node) *ast.CompositeLit {
	if lit, ok := node.(*ast.CompositeLit); ok {
		if ix, ok := lit.Type.(*ast.IndexExpr); ok && isSel(ix.X, "origo", "Options") && isSel(ix.Index, "app", "App") {
			return lit
		}
	}
	return nil
}

// setField returns the element of lit that sets the field name.
func setField(lit *ast.CompositeLit, name string) *ast.KeyValueExpr {
	for _, el := range lit.Elts {
		if kv, ok := el.(*ast.KeyValueExpr); ok {
			if id, ok := kv.Key.(*ast.Ident); ok && id.Name == name {
				return kv
			}
		}
	}
	return nil
}

// configLit returns node when it is an origo.Config{...} literal.
func configLit(node ast.Node) *ast.CompositeLit {
	if lit, ok := node.(*ast.CompositeLit); ok && isSel(lit.Type, "origo", "Config") {
		return lit
	}
	return nil
}

// source is a parsed file that insert changes.
type source struct {
	name    string
	src     []byte
	fset    *token.FileSet
	file    *ast.File
	changes []change
}

type change struct {
	from, to int // the bytes replaced
	text     string
}

func (s *source) offset(p token.Pos) int { return s.fset.Position(p).Offset }
func (s *source) line(p token.Pos) int   { return s.fset.Position(p).Line }
func (s *source) text(n ast.Node) string { return string(s.src[s.offset(n.Pos()):s.offset(n.End())]) }

func (s *source) insert(off int, text string) {
	s.changes = append(s.changes, change{off, off, text})
}

// lineStart is the start of the line of p, when only white space comes before p on it.
func (s *source) lineStart(p token.Pos) (int, bool) {
	off := s.offset(p)
	start := bytes.LastIndexByte(s.src[:off], '\n') + 1
	return start, len(bytes.TrimSpace(s.src[start:off])) == 0
}

// element adds text to lit, on the line of the last element if the closing brace is on
// it too. The first element goes on a line of its own unless inline is set.
func (s *source) element(lit *ast.CompositeLit, text string, inline bool) {
	if n := len(lit.Elts); n > 0 && s.line(lit.Elts[n-1].End()) == s.line(lit.Rbrace) {
		s.insert(s.offset(lit.Elts[n-1].End()), ", "+text)
	} else if n == 0 && inline {
		s.insert(s.offset(lit.Rbrace), text)
	} else {
		s.before(lit.Rbrace, text+",")
	}
}

// before adds text on lines of its own above the closing brace.
func (s *source) before(rbrace token.Pos, text string) {
	if off, ok := s.lineStart(rbrace); ok {
		s.insert(off, text+"\n")
	} else {
		s.insert(s.offset(rbrace), "\n"+text+"\n")
	}
}

// insert adds the entry of r to src, the file name, with the imports it lacks. It
// returns the formatted file and the lines it added, or "" when the entry is there.
func insert(name string, src []byte, r Registration) ([]byte, string, error) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, name, src, parser.ParseComments|parser.SkipObjectResolution)
	if err != nil {
		return nil, "", err
	}
	s := &source{name: name, src: src, fset: fset, file: f}
	nodes := anchorNodes(f, r.Anchor)
	if len(nodes) != 1 {
		return nil, "", fmt.Errorf("%s: %d of %s", name, len(nodes), r.Anchor)
	}
	if refs := references(f, ""); slices.ContainsFunc(r.Unless, func(ref string) bool { return refs[ref] }) {
		return src, "", nil
	}
	entry, err := s.imports(r)
	if err != nil {
		return nil, "", err
	}
	line, err := s.place(nodes[0], r, entry)
	if err != nil || line == "" || len(s.changes) == 0 {
		return src, "", err
	}
	out, err := s.apply()
	return out, line, err
}

// apply returns the formatted file with the changes made.
func (s *source) apply() ([]byte, error) {
	slices.SortStableFunc(s.changes, func(a, b change) int { return a.from - b.from })
	out := slices.Clone(s.src)
	// Later offsets first, so earlier ones stay valid.
	for _, c := range slices.Backward(s.changes) {
		out = slices.Replace(out, c.from, c.to, []byte(c.text)...)
	}
	formatted, err := format.Source(out)
	if err != nil {
		return nil, fmt.Errorf("%s: the registration does not fit: %w", s.name, err)
	}
	return formatted, nil
}

// place adds entry at the anchor node and returns it as it stands there, or "" when the
// anchor already has it.
func (s *source) place(node ast.Node, r Registration, entry string) (string, error) {
	key, _, _ := strings.Cut(entry, ":")
	switch r.Anchor {
	case RoutesRegister, MigrationsAll, BootstrapModels, BootstrapConfigure:
		if bytes.Contains(squash(s.src), squash([]byte(entry))) {
			return "", nil
		}
	}
	switch r.Anchor {
	case RoutesRegister:
		fn := node.(*ast.FuncDecl)
		if names := params(fn.Type); len(names) != 1 || names[0] != "a" {
			return "", fmt.Errorf("%s: the parameter of Register is not named a", s.name)
		}
		s.before(fn.Body.Rbrace, entry)
	case MigrationsAll, BootstrapModels:
		s.element(node.(*ast.CompositeLit), entry, false)
		entry += ","
	case ConfigOrigo:
		lit := node.(*ast.CompositeLit)
		if setField(lit, key) != nil {
			return "", nil
		}
		s.element(lit, entry, false)
		entry += ","
	case ConfigChannels:
		lit := node.(*ast.CompositeLit)
		kv := setField(lit, "Channels")
		if kv == nil {
			entry = "Channels: []core.Channel{" + entry + "}"
			s.element(lit, entry, false)
			return entry + ",", nil
		}
		channels, ok := kv.Value.(*ast.CompositeLit)
		if !ok {
			return "", fmt.Errorf("%s: Channels is not a []core.Channel{...} literal", s.name)
		}
		s.element(channels, entry, true)
	case AppFields:
		st := node.(*ast.StructType)
		for _, fd := range st.Fields.List {
			if len(fd.Names) == 0 && s.text(fd.Type) == entry {
				return "", nil
			}
		}
		core := coreField(st)
		end, text := core.End(), "\n"+entry
		if core.Comment != nil {
			end = core.Comment.End()
		}
		if s.line(end) == s.line(st.Fields.Closing) {
			text += "\n"
		}
		s.insert(s.offset(end), text)
	case BootstrapApp:
		lit := node.(*ast.CompositeLit)
		kv := setField(lit, "App")
		if kv == nil {
			entry = "App: app.App{" + entry + "},"
			s.insert(s.offset(lit.Lbrace)+1, "\n"+entry)
			return entry, nil
		}
		app, ok := kv.Value.(*ast.CompositeLit)
		if !ok || !isSel(app.Type, "app", "App") {
			return "", fmt.Errorf("%s: App is not an app.App{...} literal", s.name)
		}
		if setField(app, key) != nil {
			return "", nil
		}
		s.element(app, entry, true)
	case BootstrapConfigure:
		fn := node.(*ast.FuncLit)
		if err := s.configure(fn, entry); err != nil {
			return "", err
		}
		if m := defines.FindStringSubmatch(entry); len(m) == 2 && declares(fn.Body, m[1]) {
			entry = "{\n" + entry + "\n}"
		}
		s.before(fn.Body.Rbrace, entry)
	case BootstrapDrivers:
		return s.driver(node.(*ast.FuncLit), r.Of, entry)
	case BootstrapImport:
		return r.Imports[0].String(), nil
	}
	return entry, nil
}

// defines matches the variable an entry of BootstrapConfigure starts with.
var defines = regexp.MustCompile(`(?m)^(\w+) := `)

// params are the names of the parameters of a function.
func params(fn *ast.FuncType) []string {
	var names []string
	for _, p := range fn.Params.List {
		for _, id := range p.Names {
			names = append(names, id.Name)
		}
	}
	return names
}

// configure checks that entry can go at the end of Configure, and names the parameters
// it uses.
func (s *source) configure(fn *ast.FuncLit, entry string) error {
	names := params(fn.Type)
	if len(names) != 2 {
		return fmt.Errorf("%s: Configure does not name its two parameters", s.name)
	}
	var i int
	for _, p := range fn.Type.Params.List {
		for _, id := range p.Names {
			want := [2]string{"cfg", "env"}[i]
			i++
			if id.Name == want || !regexp.MustCompile(`\b`+want+`\b`).MatchString(entry) {
				continue
			}
			if id.Name != "_" {
				return fmt.Errorf("%s: a parameter of Configure is named %s, not %s", s.name, id.Name, want)
			}
			off := s.offset(id.Pos())
			s.changes = append(s.changes, change{off, off + 1, want})
		}
	}
	returns := false
	ast.Inspect(fn.Body, func(node ast.Node) bool {
		switch node.(type) {
		case *ast.FuncLit:
			return false
		case *ast.ReturnStmt:
			returns = true
		}
		return true
	})
	if returns {
		return fmt.Errorf("%s: Configure returns early, so a line at its end may not run", s.name)
	}
	return nil
}

// declares reports whether body declares name.
func declares(body *ast.BlockStmt, name string) bool {
	found := false
	ast.Inspect(body, func(node ast.Node) bool {
		switch n := node.(type) {
		case *ast.AssignStmt:
			for _, l := range n.Lhs {
				if id, ok := l.(*ast.Ident); ok && n.Tok == token.DEFINE && id.Name == name {
					found = true
				}
			}
		case *ast.ValueSpec:
			found = found || slices.ContainsFunc(n.Names, func(id *ast.Ident) bool { return id.Name == name })
		}
		return true
	})
	return found
}

// driver adds entry to the drivers of the package of: to the literal a statement of
// Configure assigns to Drivers, or in a new such statement. It refuses drivers set in any
// other way, such as under a condition.
func (s *source) driver(fn *ast.FuncLit, of, entry string) (string, error) {
	pkg := s.nameOf(of)
	// section matches origo.Section[pkg.Config](...).
	section := func(e ast.Expr) bool {
		call, ok := e.(*ast.CallExpr)
		if !ok {
			return false
		}
		ix, ok := call.Fun.(*ast.IndexExpr)
		return ok && isSel(ix.X, "origo", "Section") && isSel(ix.Index, pkg, "Config")
	}
	// The variables that hold the section, the assignments of its drivers at the top of
	// Configure, and everything else that sets them.
	vars := map[string]bool{}
	drivers := func(e ast.Expr) bool {
		sel, ok := e.(*ast.SelectorExpr)
		if !ok || sel.Sel.Name != "Drivers" {
			return false
		}
		id, ok := sel.X.(*ast.Ident)
		return ok && vars[id.Name] || section(sel.X)
	}
	var lits []*ast.CompositeLit
	mentions := 0
	ast.Inspect(fn.Body, func(node ast.Node) bool {
		switch n := node.(type) {
		case *ast.AssignStmt:
			for i, l := range n.Lhs {
				if id, ok := l.(*ast.Ident); ok && i < len(n.Rhs) && section(n.Rhs[i]) {
					vars[id.Name] = true
				}
			}
		case *ast.SelectorExpr:
			if drivers(n) {
				mentions++
			}
		case *ast.CompositeLit:
			if isSel(n.Type, pkg, "Config") && setField(n, "Drivers") != nil {
				mentions++
			}
		}
		return true
	})
	for _, stmt := range fn.Body.List {
		as, ok := stmt.(*ast.AssignStmt)
		if !ok || len(as.Lhs) != 1 || len(as.Rhs) != 1 || !drivers(as.Lhs[0]) {
			continue
		}
		if lit, ok := as.Rhs[0].(*ast.CompositeLit); ok {
			lits = append(lits, lit)
		}
	}
	switch {
	case mentions == 0:
		line := fmt.Sprintf("origo.Section[%s.Config](cfg).Drivers = []%s.Driver{%s}", pkg, pkg, entry)
		if err := s.configure(fn, line); err != nil {
			return "", err
		}
		s.before(fn.Body.Rbrace, line)
		return line, nil
	case mentions == 1 && len(lits) == 1:
		s.element(lits[0], entry, true)
		return entry, nil
	}
	return "", fmt.Errorf("%s: Configure sets the Drivers of %s in another way than origo.Section[%s.Config](cfg).Drivers = []%s.Driver{...}", s.name, pkg, pkg, pkg)
}

// spec returns the import of p, preferring one with a name.
func (s *source) spec(p string) *ast.ImportSpec {
	var blank *ast.ImportSpec
	for _, spec := range s.file.Imports {
		if unquote(spec.Path.Value) != p {
			continue
		}
		if spec.Name == nil || spec.Name.Name != "_" {
			return spec
		}
		blank = spec
	}
	return blank
}

// nameOf is the name the file has, or gets, for the package p.
func (s *source) nameOf(p string) string {
	if spec := s.spec(p); spec != nil && importName(spec.Name, p) != "_" {
		return importName(spec.Name, p)
	}
	return importName(nil, p)
}

// references returns what f refers to, as import path and name: the names of the packages
// it imports, such as github.com/go-origo/origo/auth.Auth, and those of its own package,
// pkg. An instance has the last name of its type argument too, as in .../model.Of[User].
func references(f *ast.File, pkg string) map[string]bool {
	paths := map[string]string{}
	for _, spec := range f.Imports {
		p := unquote(spec.Path.Value)
		paths[importName(spec.Name, p)] = p
	}
	name := func(e ast.Expr) (full, last string) {
		switch e := e.(type) {
		case *ast.Ident:
			return pkg + "." + e.Name, e.Name
		case *ast.SelectorExpr:
			if x, ok := e.X.(*ast.Ident); ok && paths[x.Name] != "" {
				return paths[x.Name] + "." + e.Sel.Name, e.Sel.Name
			}
		}
		return "", ""
	}
	refs := map[string]bool{}
	declared := map[*ast.Ident]bool{} // or the name of a field
	ast.Inspect(f, func(node ast.Node) bool {
		switch n := node.(type) {
		case *ast.FuncDecl:
			declared[n.Name] = true
		case *ast.TypeSpec:
			declared[n.Name] = true
		case *ast.ValueSpec:
			for _, id := range n.Names {
				declared[id] = true
			}
		case *ast.Field:
			for _, id := range n.Names {
				declared[id] = true
			}
		case *ast.KeyValueExpr:
			if id, ok := n.Key.(*ast.Ident); ok {
				declared[id] = true
			}
		case *ast.IndexExpr:
			full, _ := name(n.X)
			_, arg := name(n.Index)
			refs[full+"["+arg+"]"] = true
		case *ast.SelectorExpr:
			declared[n.Sel] = true
			full, _ := name(n)
			refs[full] = true
		case *ast.Ident:
			if !declared[n] {
				refs[pkg+"."+n.Name] = true
			}
		}
		return true
	})
	return refs
}

// imports adds the imports of r the file lacks, and returns its entry with the names the
// file has for the others.
func (s *source) imports(r Registration) (string, error) {
	entry := r.Entry
	taken := map[string]string{} // name -> path
	for _, spec := range s.file.Imports {
		p := unquote(spec.Path.Value)
		taken[importName(spec.Name, p)] = p
	}
	for _, im := range r.Imports {
		name := cmp.Or(im.Name, importName(nil, im.Path))
		have := s.spec(im.Path)
		if have != nil {
			current := importName(have.Name, im.Path)
			if name == "_" || current == name {
				continue
			}
			if current != "_" {
				entry = rename(entry, name, current)
				continue
			}
		}
		if p, ok := taken[name]; ok && name != "_" {
			return "", fmt.Errorf("%s: %s already names %q, so %q cannot be imported as %s", s.name, name, p, im.Path, name)
		}
		taken[name] = im.Path
		if have != nil { // a blank import gives way to the one with a name
			s.changes = append(s.changes, change{s.offset(have.Pos()), s.offset(specEnd(have)), im.String()})
			continue
		}
		if len(s.file.Imports) == 0 {
			return "", fmt.Errorf("%s: no import block to add imports to", s.name)
		}
		best, group := s.neighbour(im.Path)
		text := im.String()
		if !grouped(s.file, best) {
			text = "import " + text
		}
		s.insert(s.offset(specEnd(best)), group+text)
	}
	return entry, nil
}

// neighbour returns the import that one of p goes after, and what separates the two: the
// import whose path shares the most leading elements, so p joins its group (standard
// library, framework or the app's own), or the last one, when p starts a group.
func (s *source) neighbour(p string) (*ast.ImportSpec, string) {
	specs := s.file.Imports
	best := specs[0]
	for _, spec := range specs[1:] {
		if shared(unquote(spec.Path.Value), p) > shared(unquote(best.Path.Value), p) {
			best = spec
		}
	}
	need := min(2, strings.Count(p, "/"))
	if first, _, _ := strings.Cut(p, "/"); !strings.Contains(first, ".") { // the app's own, in a module such as shop
		need = 1
	}
	if shared(unquote(best.Path.Value), p) < need {
		return specs[len(specs)-1], "\n\n"
	}
	return best, "\n"
}

func specEnd(spec *ast.ImportSpec) token.Pos {
	if spec.Comment != nil {
		return spec.Comment.End()
	}
	return spec.End()
}

// rename replaces the package name from with to in a line of Go.
func rename(entry, from, to string) string {
	return regexp.MustCompile(`(^|[^.\w])`+regexp.QuoteMeta(from)+`\.`).ReplaceAllString(entry, "${1}"+to+".")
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
// of its path, except for origo/database, which is package db.
func importName(alias *ast.Ident, p string) string {
	switch {
	case alias != nil:
		return alias.Name
	case p == origoPath+"/database":
		return "db"
	}
	return path.Base(p)
}

// squash returns the tokens of b, each with a space on either side, so an entry already in
// the file is found however it was formatted, and one in a comment is not.
func squash(b []byte) []byte {
	var s scanner.Scanner
	fset := token.NewFileSet()
	s.Init(fset.AddFile("", -1, len(b)), b, func(token.Position, string) {}, 0)
	out := []byte{' '}
	for {
		_, tok, lit := s.Scan()
		switch {
		case tok == token.EOF:
			return out
		case tok == token.SEMICOLON && lit == "\n":
			continue
		case lit == "" || tok == token.SEMICOLON:
			lit = tok.String()
		}
		out = append(append(out, lit...), ' ')
	}
}
