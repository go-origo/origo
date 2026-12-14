package check

import (
	"go/ast"
	"go/types"
)

var errorType = types.Universe.Lookup("error").Type()

// resultReturns finds the Go 1.27.4 miscompile from docs/reproducers/go127-result-identity:
// "return f(...)" where f's results include a core.Result whose type mentions a type parameter
// and the function returns plain error there. Single-value and non-generic returns are fine.
func resultReturns(info *types.Info, file *ast.File) []*ast.ReturnStmt {
	var found []*ast.ReturnStmt
	ast.Inspect(file, func(n ast.Node) bool {
		var body *ast.BlockStmt
		var sig *types.Signature
		switch f := n.(type) {
		case *ast.FuncDecl:
			if fn, ok := info.Defs[f.Name].(*types.Func); ok {
				body, sig = f.Body, fn.Signature()
			}
		case *ast.FuncLit:
			body = f.Body
			sig, _ = info.TypeOf(f).(*types.Signature)
		default:
			return true
		}
		if body == nil || sig == nil {
			return true
		}
		ast.Inspect(body, func(m ast.Node) bool {
			switch r := m.(type) {
			case *ast.FuncLit:
				return false // the outer Inspect checks it against its own signature
			case *ast.ReturnStmt:
				if returnsShapedResultAsError(info, sig, r) {
					found = append(found, r)
				}
			}
			return true
		})
		return true
	})
	return found
}

func returnsShapedResultAsError(info *types.Info, sig *types.Signature, r *ast.ReturnStmt) bool {
	if len(r.Results) != 1 || sig.Results().Len() < 2 {
		return false
	}
	if _, isCall := unwrapParen(r.Results[0]).(*ast.CallExpr); !isCall {
		return false
	}
	tuple, ok := info.TypeOf(r.Results[0]).(*types.Tuple)
	if !ok || tuple.Len() != sig.Results().Len() {
		return false
	}
	for i := range tuple.Len() {
		t := tuple.At(i).Type()
		if isCoreResultType(t) && hasTypeParam(t) && types.Identical(sig.Results().At(i).Type(), errorType) {
			return true
		}
	}
	return false
}

func hasTypeParam(t types.Type) bool {
	switch t := types.Unalias(t).(type) {
	case *types.TypeParam:
		return true
	case *types.Named:
		for arg := range t.TypeArgs().Types() {
			if hasTypeParam(arg) {
				return true
			}
		}
	case *types.Pointer:
		return hasTypeParam(t.Elem())
	case *types.Slice:
		return hasTypeParam(t.Elem())
	case *types.Array:
		return hasTypeParam(t.Elem())
	case *types.Map:
		return hasTypeParam(t.Key()) || hasTypeParam(t.Elem())
	}
	return false
}
