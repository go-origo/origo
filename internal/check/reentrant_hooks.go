package check

import (
	"go/ast"
	"go/types"
)

const webPkgPath = "github.com/go-origo/origo/web"

// reentrantHookCalls finds Build, Commands, or web.Spec calls written directly
// inside a function literal passed to OnBuild or OnOpenAPI. Build holds its lock
// while the hooks run, so these calls deadlock. Calls through named helpers are
// not followed.
func reentrantHookCalls(info *types.Info, file *ast.File) []*ast.CallExpr {
	var found []*ast.CallExpr
	ast.Inspect(file, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		sel := callSelector(call)
		if sel == nil || (sel.Sel.Name != "OnBuild" && sel.Sel.Name != "OnOpenAPI") || !isCoreOrExtMethod(selectionFunc(info, sel)) {
			return true
		}
		for _, arg := range call.Args {
			lit, ok := unwrapParen(arg).(*ast.FuncLit)
			if !ok {
				continue
			}
			ast.Inspect(lit.Body, func(m ast.Node) bool {
				inner, ok := m.(*ast.CallExpr)
				if !ok {
					return true
				}
				if s := callSelector(inner); s != nil && isReentrantBuildCall(selectionFunc(info, s)) {
					found = append(found, inner)
				}
				return true
			})
		}
		return true
	})
	return found
}

func isReentrantBuildCall(fn *types.Func) bool {
	if fn == nil || fn.Pkg() == nil {
		return false
	}
	switch fn.Origin().Pkg().Path() {
	case corePkgPath:
		return fn.Name() == "Build" || fn.Name() == "Commands"
	case webPkgPath:
		return fn.Name() == "Spec" && fn.Signature().Recv() == nil
	}
	return false
}
