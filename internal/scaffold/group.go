package scaffold

import (
	"go/ast"
	"go/parser"
	"go/token"
	"slices"
)

// Group is the branch the HTTP commands of an app are registered on. The zero value
// is none: they go on the app itself, with their own path.
type Group struct {
	Name   string // the variable in routes.Register
	Prefix string // the prefix of its HTTP paths
	// Declared is set when the branch itself says who may call its commands, with
	// Public or WithAuth.
	Declared bool
}

// apiGroup is the one origo new writes, for the paths web.CORSConfig opens to other
// origins by default.
var apiGroup = Group{Name: "api", Prefix: "/api"}

// findGroup returns the group of the app under root: the variable api of
// routes.Register, whatever its prefix, as in
//
//	api := a.HTTP("/api").Branch()
//
// Only this form, with a literal path, is recognised. An app without one, such as one
// older than the group, has none.
func findGroup(root string) Group {
	name, src, err := newTree(root).find("routes", RoutesRegister)
	if err != nil {
		return Group{} // Register reports it
	}
	f, err := parser.ParseFile(token.NewFileSet(), name, src, parser.SkipObjectResolution)
	if err != nil {
		return Group{}
	}
	for _, d := range f.Decls {
		fn, ok := d.(*ast.FuncDecl)
		if !ok || fn.Recv != nil || fn.Name.Name != "Register" || fn.Body == nil {
			continue
		}
		for _, stmt := range fn.Body.List {
			as, ok := stmt.(*ast.AssignStmt)
			if !ok || as.Tok != token.DEFINE || len(as.Lhs) != 1 || len(as.Rhs) != 1 {
				continue
			}
			if id, ok := as.Lhs[0].(*ast.Ident); !ok || id.Name != apiGroup.Name {
				continue
			}
			if prefix, ok := branchPrefix(as.Rhs[0]); ok {
				return Group{Name: apiGroup.Name, Prefix: prefix, Declared: chainOf(as.Rhs[0], nil).has("Public", "WithAuth")}
			}
		}
	}
	return Group{}
}

// hasAuth reports whether the App of the app under root embeds auth.Auth.
func hasAuth(root string) bool {
	name, src, err := newTree(root).find("app", AppFields)
	if err != nil {
		return false
	}
	f, err := parser.ParseFile(token.NewFileSet(), name, src, parser.SkipObjectResolution)
	return err == nil && slices.ContainsFunc(f.Imports, func(im *ast.ImportSpec) bool {
		return unquote(im.Path.Value) == origoPath+"/auth"
	})
}

// lacksGRPC reports whether the app under root has an App, and its package does not import
// origo/grpc: the method GRPC of its chains comes from the extension of that package. An App
// that is not where origo new puts it is not judged.
func lacksGRPC(root string) bool {
	t := newTree(root)
	if _, _, err := t.find("app", AppFields); err != nil {
		return false
	}
	names, err := t.goFiles("app")
	if err != nil {
		return false
	}
	for _, name := range names { // an alias of the extension may be in any of them
		src, err := t.read(name)
		if err != nil {
			return false
		}
		f, err := parser.ParseFile(token.NewFileSet(), name, src, parser.ImportsOnly)
		if err != nil || slices.ContainsFunc(f.Imports, func(im *ast.ImportSpec) bool {
			return unquote(im.Path.Value) == origoPath+"/grpc"
		}) {
			return false
		}
	}
	return true
}

// branchPrefix returns the HTTP prefix of a chain that ends with Branch.
func branchPrefix(e ast.Expr) (string, bool) {
	var methods []string
	var prefix string
	for {
		call, ok := e.(*ast.CallExpr)
		if !ok {
			break
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok {
			break
		}
		methods = append(methods, sel.Sel.Name)
		if sel.Sel.Name == "HTTP" && len(call.Args) > 0 {
			if lit, ok := call.Args[0].(*ast.BasicLit); ok {
				prefix = unquote(lit.Value)
			}
		}
		e = sel.X
	}
	return prefix, len(methods) > 0 && methods[0] == "Branch" && slices.Contains(methods, "HTTP") && prefix != ""
}
