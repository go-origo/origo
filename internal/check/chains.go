package check

import (
	"go/ast"
	"go/types"
)

func isCoreOrExtMethod(fn *types.Func) bool {
	if fn == nil {
		return false
	}
	orig := fn.Origin()
	sig, ok := orig.Type().(*types.Signature)
	if !ok || sig.Recv() == nil {
		return false
	}
	if orig.Pkg() != nil && orig.Pkg().Path() == corePkgPath {
		return true
	}
	return embedsCoreExtOrCore(sig.Recv().Type(), make(map[*types.TypeName]bool))
}

// isAIFunction reports whether fn is ai.Function, which makes a tool of a command function.
func isAIFunction(fn *types.Func) bool {
	return fn.Name() == "Function" && fn.Pkg() != nil && fn.Pkg().Path() == aiPkgPath
}

func isOrigoChainMethod(fn *types.Func) bool {
	if !isCoreOrExtMethod(fn) {
		return false
	}
	sig, ok := fn.Origin().Type().(*types.Signature)
	if !ok || sig.Results().Len() != 1 {
		return false
	}
	ptr, ok := types.Unalias(sig.Results().At(0).Type()).(*types.Pointer)
	if !ok {
		return false
	}
	elem := types.Unalias(ptr.Elem())
	if _, isTP := elem.(*types.TypeParam); isTP {
		return true
	}
	return embedsCoreExtOrCore(elem, make(map[*types.TypeName]bool))
}

func isUnclosedChainCall(info *types.Info, sel *ast.SelectorExpr) bool {
	fn := selectionFunc(info, sel)
	if fn == nil || !isOrigoChainMethod(fn) {
		return false
	}
	if chainBuilderMethods[sel.Sel.Name] {
		return true
	}
	if chainCloserMethods[sel.Sel.Name] {
		return false
	}
	return hasChainBuilderAncestor(info, sel.X)
}

// isDiscardedBranch reports a .Branch() whose result is dropped: its prefix and middleware reach nothing.
func isDiscardedBranch(info *types.Info, sel *ast.SelectorExpr) bool {
	return sel.Sel.Name == "Branch" && isOrigoChainMethod(selectionFunc(info, sel))
}

func hasChainBuilderAncestor(info *types.Info, expr ast.Expr) bool {
	for {
		call, ok := unwrapParen(expr).(*ast.CallExpr)
		if !ok {
			return false
		}
		sel := callSelector(call)
		if sel == nil {
			return false
		}
		fn := selectionFunc(info, sel)
		if fn != nil && chainBuilderMethods[sel.Sel.Name] && isOrigoChainMethod(fn) {
			return true
		}
		expr = sel.X
	}
}

func recordChainParam(info *types.Info, arg ast.Expr, chainParams map[*types.Var]bool, chainHelpers map[funcKey]bool) {
	if lit, ok := unwrapParen(arg).(*ast.FuncLit); ok {
		if lit.Type.Params != nil && len(lit.Type.Params.List) > 0 && len(lit.Type.Params.List[0].Names) > 0 {
			if v, ok := info.Defs[lit.Type.Params.List[0].Names[0]].(*types.Var); ok {
				chainParams[v] = true
			}
		}
		return
	}
	if fn := resolveFuncObj(info, arg); fn != nil {
		chainHelpers[makeFuncKey(fn)] = true
	}
}

func usesChainParam(info *types.Info, call *ast.CallExpr, chainParams map[*types.Var]bool) bool {
	if len(chainParams) == 0 {
		return false
	}
	expr := ast.Expr(call)
	for {
		c, ok := unwrapParen(expr).(*ast.CallExpr)
		if !ok {
			break
		}
		sel := callSelector(c)
		if sel == nil {
			return false
		}
		expr = sel.X
	}
	ident, ok := unwrapParen(expr).(*ast.Ident)
	if !ok {
		return false
	}
	v, ok := info.Uses[ident].(*types.Var)
	return ok && chainParams[v]
}
