package check

import (
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

const origoPkgPath = "github.com/go-origo/origo"

// modulePackages tells whether a package reads an origo module from ctx: it has
// a package-level variable initialized by origo.Register and calls that
// variable's From method. A package whose functions never call From, such as
// one that only registers a module for its Start and Stop, reads nothing from
// ctx. Export data leaves unexported variables
// out, so the package's source is parsed, once.
type modulePackages struct {
	pkgs  map[string]listPackage
	cache map[string]bool
}

func (m *modulePackages) readsModule(path string) bool {
	if v, ok := m.cache[path]; ok {
		return v
	}
	pkg, ok := m.pkgs[path]
	found := ok && slices.Contains(pkg.Imports, origoPkgPath) && sourceReadsModule(pkg)
	m.cache[path] = found
	return found
}

func sourceReadsModule(pkg listPackage) bool {
	fset := token.NewFileSet()
	var files []*ast.File
	for _, name := range pkg.CompiledGoFiles {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		path := name
		if !filepath.IsAbs(path) {
			path = filepath.Join(pkg.Dir, name)
		}
		if f, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution); err == nil {
			files = append(files, f)
		}
	}
	vars := map[string]bool{}
	for _, f := range files {
		for _, name := range registeredVars(f) {
			vars[name] = true
		}
	}
	if len(vars) == 0 {
		return false
	}
	for _, f := range files {
		found := false
		ast.Inspect(f, func(n ast.Node) bool {
			sel, ok := n.(*ast.SelectorExpr)
			if ok && sel.Sel.Name == "From" {
				if id, ok := sel.X.(*ast.Ident); ok && vars[id.Name] {
					found = true
				}
			}
			return !found
		})
		if found {
			return true
		}
	}
	return false
}

// registeredVars returns the package-level variables of f initialized by
// origo.Register.
func registeredVars(f *ast.File) []string {
	local := ""
	for _, imp := range f.Imports {
		if p, err := strconv.Unquote(imp.Path.Value); err == nil && p == origoPkgPath {
			local = "origo"
			if imp.Name != nil {
				local = imp.Name.Name
			}
		}
	}
	if local == "" || local == "_" || local == "." {
		return nil
	}
	var names []string
	for _, decl := range f.Decls {
		gd, ok := decl.(*ast.GenDecl)
		if !ok || gd.Tok != token.VAR {
			continue
		}
		for _, spec := range gd.Specs {
			vs := spec.(*ast.ValueSpec)
			for i, v := range vs.Values {
				if i < len(vs.Names) && vs.Names[i].Name != "_" && isRegisterCall(v, local) {
					names = append(names, vs.Names[i].Name)
				}
			}
		}
	}
	return names
}

func isRegisterCall(e ast.Expr, local string) bool {
	call, ok := unwrapParen(e).(*ast.CallExpr)
	if !ok {
		return false
	}
	fun := call.Fun
	switch x := fun.(type) {
	case *ast.IndexExpr:
		fun = x.X
	case *ast.IndexListExpr:
		fun = x.X
	}
	sel, ok := fun.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != "Register" {
		return false
	}
	id, ok := sel.X.(*ast.Ident)
	return ok && id.Name == local
}

// backgroundToModuleCalls finds context.Background() or context.TODO() passed
// straight to a function of a package that registers an origo module. Such a
// function reads the module's state from ctx, which only an invocation of an
// origo app carries, so the call always fails at run time.
func backgroundToModuleCalls(info *types.Info, file *ast.File, mods *modulePackages) []dbFinding {
	var found []dbFinding
	ast.Inspect(file, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		fn := calleeFunc(info, call)
		if fn == nil || fn.Pkg() == nil || !mods.readsModule(fn.Origin().Pkg().Path()) {
			return true
		}
		for _, arg := range call.Args {
			name := backgroundCall(info, arg)
			if name == "" {
				continue
			}
			found = append(found, dbFinding{
				pos:    arg.Pos(),
				end:    call.End(),
				code:   CodeBackgroundCtx,
				ignore: "ctx",
				msg: "passes context." + name + "() to " + fn.Pkg().Name() + "." + fn.Name() +
					", which reads its module from ctx and fails outside a command: pass the command's ctx",
			})
		}
		return true
	})
	return found
}

func calleeFunc(info *types.Info, call *ast.CallExpr) *types.Func {
	fun := unwrapParen(call.Fun)
	switch x := fun.(type) {
	case *ast.IndexExpr:
		fun = x.X
	case *ast.IndexListExpr:
		fun = x.X
	}
	switch x := fun.(type) {
	case *ast.Ident:
		fn, _ := info.Uses[x].(*types.Func)
		return fn
	case *ast.SelectorExpr:
		if fn := selectionFunc(info, x); fn != nil {
			return fn
		}
		fn, _ := info.Uses[x.Sel].(*types.Func)
		return fn
	}
	return nil
}

// backgroundCall returns "Background" or "TODO" when e calls that function of
// package context.
func backgroundCall(info *types.Info, e ast.Expr) string {
	call, ok := unwrapParen(e).(*ast.CallExpr)
	if !ok || len(call.Args) != 0 {
		return ""
	}
	sel, ok := unwrapParen(call.Fun).(*ast.SelectorExpr)
	if !ok {
		return ""
	}
	fn, ok := info.Uses[sel.Sel].(*types.Func)
	if !ok || fn.Pkg() == nil || fn.Pkg().Path() != "context" {
		return ""
	}
	if fn.Name() == "Background" || fn.Name() == "TODO" {
		return fn.Name()
	}
	return ""
}
