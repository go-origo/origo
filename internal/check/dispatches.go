package check

import (
	"cmp"
	"context"
	"go/ast"
	"go/constant"
	"go/types"
	"slices"
	"strings"
)

// Dispatch is a call to the Dispatch method of a core.Event or
// core.KeyedEvent found in the source.
type Dispatch struct {
	// Event is the event's name, empty when the source does not give it as a
	// constant.
	Event string `json:"event,omitzero"`
	// Expr is the receiver as written, such as todos.Completed.
	Expr  string `json:"expr"`
	Keyed bool   `json:"keyed,omitzero"`
	// Func is the function the call is in, such as todos.Service.Complete;
	// empty at package level.
	Func string `json:"func,omitzero"`
	File string `json:"file"`
	Line int    `json:"line"`
}

// Dispatches type-checks the packages patterns name in dir and returns the
// event dispatches their non-test files make, sorted by event and position.
// An event is named when its variable is declared in those packages as a
// conversion of a constant, such as var Completed = core.Event[T]("todos.completed"),
// or when the call converts one itself. It runs go list, so use it on modules
// you trust.
func Dispatches(ctx context.Context, dir string, patterns ...string) ([]Dispatch, error) {
	loaded, err := typeCheck(ctx, dir, patterns)
	if err != nil || loaded == nil {
		return nil, err
	}
	baseDir := resolveBaseDir(dir)
	// Keyed by package path and name: another package sees the variable
	// through export data, as a different types.Object.
	names := map[string]string{}
	for _, cp := range loaded.checked {
		for _, f := range cp.files {
			for _, decl := range f.Decls {
				gd, ok := decl.(*ast.GenDecl)
				if !ok {
					continue
				}
				for _, spec := range gd.Specs {
					vs, ok := spec.(*ast.ValueSpec)
					if !ok || len(vs.Values) != len(vs.Names) {
						continue
					}
					for i, id := range vs.Names {
						if name, ok := eventName(cp.info, vs.Values[i]); ok {
							names[objKey(cp.info.Defs[id])] = name
						}
					}
				}
			}
		}
	}
	out := []Dispatch{}
	for _, cp := range loaded.checked {
		for _, f := range cp.files {
			ast.Inspect(f, func(n ast.Node) bool {
				fd, ok := n.(*ast.FuncDecl)
				if !ok {
					return true
				}
				ast.Inspect(fd, func(n ast.Node) bool {
					call, ok := n.(*ast.CallExpr)
					if !ok {
						return true
					}
					sel, ok := unwrapParen(call.Fun).(*ast.SelectorExpr)
					if !ok || sel.Sel.Name != "Dispatch" {
						return true
					}
					keyed, ok := eventType(cp.info.TypeOf(sel.X))
					if !ok {
						return true
					}
					d := Dispatch{Expr: types.ExprString(sel.X), Keyed: keyed, Func: funcDeclName(cp.info, fd)}
					if name, ok := eventName(cp.info, sel.X); ok {
						d.Event = name
					} else if id := identOf(sel.X); id != nil {
						d.Event = names[objKey(cp.info.Uses[id])]
					}
					pos := loaded.fset.Position(call.Pos())
					d.File, d.Line = relPath(baseDir, pos.Filename), pos.Line
					out = append(out, d)
					return true
				})
				return false
			})
		}
	}
	slices.SortFunc(out, func(a, b Dispatch) int {
		return cmp.Or(cmp.Compare(a.Event, b.Event), cmp.Compare(a.File, b.File), cmp.Compare(a.Line, b.Line))
	})
	return out, nil
}

// eventType reports whether t is a core.Event or core.KeyedEvent, and which.
func eventType(t types.Type) (keyed, ok bool) {
	n, isNamed := types.Unalias(t).(*types.Named)
	if !isNamed || n.Obj().Pkg() == nil || n.Obj().Pkg().Path() != corePkgPath {
		return false, false
	}
	switch n.Origin().Obj().Name() {
	case "Event":
		return false, true
	case "KeyedEvent":
		return true, true
	}
	return false, false
}

// eventName returns the constant name e gives an event, when e converts a
// constant to an event type, such as core.Event[T]("todos.completed").
func eventName(info *types.Info, e ast.Expr) (string, bool) {
	call, ok := unwrapParen(e).(*ast.CallExpr)
	if !ok || len(call.Args) != 1 {
		return "", false
	}
	if tv, ok := info.Types[call.Fun]; !ok || !tv.IsType() {
		return "", false
	}
	if _, ok := eventType(info.TypeOf(call)); !ok {
		return "", false
	}
	tv, ok := info.Types[call.Args[0]]
	if !ok || tv.Value == nil || tv.Value.Kind() != constant.String {
		return "", false
	}
	return constant.StringVal(tv.Value), true
}

func objKey(obj types.Object) string {
	if obj == nil || obj.Pkg() == nil {
		return ""
	}
	return obj.Pkg().Path() + "." + obj.Name()
}

// identOf returns the identifier e names, through a package selector.
func identOf(e ast.Expr) *ast.Ident {
	switch x := unwrapParen(e).(type) {
	case *ast.Ident:
		return x
	case *ast.SelectorExpr:
		return x.Sel
	}
	return nil
}

// funcDeclName is a function's name as Info.Func writes it, without the
// package directories: todos.Complete or todos.Service.Complete.
func funcDeclName(info *types.Info, fd *ast.FuncDecl) string {
	fn, ok := info.Defs[fd.Name].(*types.Func)
	if !ok || fn.Pkg() == nil {
		return fd.Name.Name
	}
	name := fn.Pkg().Name() + "."
	if recv := fn.Signature().Recv(); recv != nil {
		t := recv.Type()
		if p, ok := t.(*types.Pointer); ok {
			t = p.Elem()
		}
		if n, ok := types.Unalias(t).(*types.Named); ok {
			name += n.Obj().Name() + "."
		}
	}
	return strings.TrimSuffix(name+fn.Name(), ".")
}
