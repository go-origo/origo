package check

import (
	"go/ast"
	"go/token"
	"go/types"
	"slices"
	"strings"
)

// isCommandSignature matches a command, func(ctx, I) (O, core.Result[L]), or a
// stream, func(ctx, I, *core.Stream[T]) core.Result[L].
func isCommandSignature(sig *types.Signature) bool {
	if sig.Variadic() || sig.Params().Len() == 0 || !isContextType(sig.Params().At(0).Type()) {
		return false
	}
	switch {
	case sig.Params().Len() == 2 && sig.Results().Len() == 2:
		return isCoreResultType(sig.Results().At(1).Type())
	case sig.Params().Len() == 3 && sig.Results().Len() == 1:
		return isCoreStreamPtr(sig.Params().At(2).Type()) && isCoreResultType(sig.Results().At(0).Type())
	}
	return false
}

func isCoreStreamPtr(t types.Type) bool {
	ptr, ok := types.Unalias(t).(*types.Pointer)
	if !ok {
		return false
	}
	named, ok := types.Unalias(ptr.Elem()).(*types.Named)
	if !ok {
		return false
	}
	obj := named.Obj()
	return obj.Pkg() != nil && obj.Pkg().Path() == corePkgPath && obj.Name() == "Stream"
}

func isContextType(t types.Type) bool {
	named, ok := types.Unalias(t).(*types.Named)
	if !ok {
		return false
	}
	obj := named.Obj()
	return obj != nil && obj.Pkg() != nil && obj.Pkg().Path() == "context" && obj.Name() == "Context"
}

func isCoreResultType(t types.Type) bool {
	named, ok := types.Unalias(t).(*types.Named)
	if !ok {
		return false
	}
	obj := named.Obj()
	return obj != nil && obj.Pkg() != nil && obj.Pkg().Path() == corePkgPath && obj.Name() == "Result"
}

func hasIgnoreUnregistered(fset *token.FileSet, file *ast.File, decl *ast.FuncDecl) bool {
	if decl.Doc != nil {
		for _, c := range decl.Doc.List {
			if isIgnoreComment(c.Text, "unregistered") {
				return true
			}
		}
	}
	end := decl.Type.End()
	if decl.Body != nil {
		end = max(end, decl.Body.Lbrace)
	}
	return hasIgnoreComment(fset, file, decl.Pos(), end, "unregistered")
}

// hasIgnoreComment reports a //origo:ignore <kind> comment inside start..end, or on its own
// line right above start (aligned with it, so a trailing comment of the previous line doesn't count).
func hasIgnoreComment(fset *token.FileSet, file *ast.File, start, end token.Pos, kind string) bool {
	first, last := fset.Position(start), fset.Position(end).Line
	for _, cg := range file.Comments {
		for _, c := range cg.List {
			p := fset.Position(c.Pos())
			inside := p.Line >= first.Line && p.Line <= last
			above := p.Line == first.Line-1 && p.Column == first.Column
			if (inside || above) && isIgnoreComment(c.Text, kind) {
				return true
			}
		}
	}
	return false
}

func isIgnoreComment(text, kind string) bool {
	var body string
	switch {
	case strings.HasPrefix(text, "//"):
		body = strings.TrimPrefix(text, "//")
	case strings.HasPrefix(text, "/*") && strings.HasSuffix(text, "*/"):
		body = strings.TrimSuffix(strings.TrimPrefix(text, "/*"), "*/")
	default:
		return false
	}
	fields := strings.Fields(body)
	return len(fields) >= 2 && fields[0] == "origo:ignore" &&
		(fields[1] == kind || strings.HasPrefix(fields[1], kind+":"))
}

func makeFuncKey(fn *types.Func) funcKey {
	if fn == nil {
		return funcKey{}
	}
	fn = fn.Origin()
	var pkgPath string
	if pkg := fn.Pkg(); pkg != nil {
		pkgPath = pkg.Path()
	}
	var recvName string
	if sig, ok := fn.Type().(*types.Signature); ok && sig.Recv() != nil {
		rt := sig.Recv().Type()
		if ptr, ok := types.Unalias(rt).(*types.Pointer); ok {
			rt = ptr.Elem()
		}
		if named, ok := types.Unalias(rt).(*types.Named); ok && named.Obj() != nil {
			recvName = named.Obj().Name()
			if pkgPath == "" && named.Obj().Pkg() != nil {
				pkgPath = named.Obj().Pkg().Path()
			}
		}
	}
	return funcKey{
		pkgPath:  pkgPath,
		recvType: recvName,
		name:     fn.Name(),
	}
}

func unwrapParen(expr ast.Expr) ast.Expr {
	for {
		p, ok := expr.(*ast.ParenExpr)
		if !ok {
			return expr
		}
		expr = p.X
	}
}

func unwrapCallableExpr(expr ast.Expr) ast.Expr {
	for {
		switch e := expr.(type) {
		case *ast.ParenExpr:
			expr = e.X
		case *ast.IndexExpr:
			expr = e.X
		case *ast.IndexListExpr:
			expr = e.X
		default:
			return expr
		}
	}
}

func callSelector(call *ast.CallExpr) *ast.SelectorExpr {
	sel, _ := unwrapCallableExpr(call.Fun).(*ast.SelectorExpr)
	return sel
}

func selectionFunc(info *types.Info, sel *ast.SelectorExpr) *types.Func {
	if s := info.Selections[sel]; s != nil {
		fn, _ := s.Obj().(*types.Func)
		return fn
	}
	fn, _ := info.Uses[sel.Sel].(*types.Func)
	return fn
}

func resolveFuncObj(info *types.Info, expr ast.Expr) *types.Func {
	switch e := unwrapCallableExpr(expr).(type) {
	case *ast.Ident:
		fn, _ := info.Uses[e].(*types.Func)
		return fn
	case *ast.SelectorExpr:
		return selectionFunc(info, e)
	default:
		return nil
	}
}

func isCoreNamed(named *types.Named, names ...string) bool {
	obj := named.Obj()
	if obj == nil || obj.Pkg() == nil || obj.Pkg().Path() != corePkgPath {
		return false
	}
	return slices.Contains(names, obj.Name())
}

func embedsCoreExtOrCore(t types.Type, seen map[*types.TypeName]bool) bool {
	if ptr, ok := types.Unalias(t).(*types.Pointer); ok {
		t = ptr.Elem()
	}
	named, ok := types.Unalias(t).(*types.Named)
	if !ok {
		return false
	}
	if isCoreNamed(named, "Core", "Ext", "App") {
		return true
	}
	obj := named.Obj()
	if obj == nil || seen[obj] {
		return false
	}
	seen[obj] = true
	st, ok := named.Underlying().(*types.Struct)
	if !ok {
		return false
	}
	for f := range st.Fields() {
		if f.Embedded() && embedsCoreExtOrCore(f.Type(), seen) {
			return true
		}
	}
	return false
}
