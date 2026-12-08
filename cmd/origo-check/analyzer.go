package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"go/ast"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
)

const corePkgPath = "github.com/go-origo/origo/core"

var registrationMethods = map[string]bool{
	"Command":  true,
	"Resolver": true,
	"With":     true,
	"WithHTTP": true,
	"WithCLI":  true,
	"WithMCP":  true,
	"WithCron": true,
	"WithWS":   true,
	"WithGRPC": true,
}

var chainBuilderMethods = map[string]bool{
	"HTTP":     true,
	"CLI":      true,
	"MCP":      true,
	"Cron":     true,
	"WS":       true,
	"GRPC":     true,
	"Doc":      true,
	"Set":      true,
	"With":     true,
	"WithHTTP": true,
	"WithCLI":  true,
	"WithMCP":  true,
	"WithCron": true,
	"WithWS":   true,
	"WithGRPC": true,
	"Before":   true,
	"Timeout":  true,
	"Chain":    true,
}

var chainCloserMethods = map[string]bool{
	"Command": true,
	"Branch":  true,
	"Handler": true,
}

type diagnostic struct {
	File    string
	Line    int
	Column  int
	Message string
}

func (d diagnostic) String() string {
	return fmt.Sprintf("%s:%d: %s", d.File, d.Line, d.Message)
}

type listPackage struct {
	Dir        string   `json:"Dir"`
	ImportPath string   `json:"ImportPath"`
	Name       string   `json:"Name"`
	ForTest    string   `json:"ForTest"`
	Export     string   `json:"Export"`
	Match      []string `json:"Match"`
	// CompiledGoFiles are what the compiler sees, cgo output included (go list -compiled).
	CompiledGoFiles []string          `json:"CompiledGoFiles"`
	ImportMap       map[string]string `json:"ImportMap"`
	Error           *listPackageError `json:"Error"`
}

type listPackageError struct {
	Err string `json:"Err"`
}

type checkedPackage struct {
	pkg   listPackage
	files []*ast.File
	info  *types.Info
}

type funcKey struct {
	pkgPath  string
	recvType string
	name     string
}

type candidate struct {
	key  funcKey
	name string
	pos  token.Position
}

type pkgImporter struct {
	base      types.Importer
	baseFrom  types.ImporterFrom
	importMap map[string]string
}

func (p *pkgImporter) Import(path string) (*types.Package, error) {
	return p.ImportFrom(path, "", 0)
}

func (p *pkgImporter) ImportFrom(path, dir string, mode types.ImportMode) (*types.Package, error) {
	if mapped, ok := p.importMap[path]; ok {
		path = mapped
	}
	if p.baseFrom != nil {
		return p.baseFrom.ImportFrom(path, dir, mode)
	}
	return p.base.Import(path)
}

func analyze(ctx context.Context, dir string, patterns ...string) ([]diagnostic, error) {
	targets, exports, err := loadPackages(ctx, dir, patterns)
	if err != nil {
		return nil, err
	}
	if len(targets) == 0 {
		return nil, nil
	}

	baseDir := resolveBaseDir(dir)
	fset := token.NewFileSet()
	baseImp := importer.ForCompiler(fset, "gc", func(path string) (io.ReadCloser, error) {
		exportPath, ok := exports[path]
		if !ok || exportPath == "" {
			return nil, fmt.Errorf("export data not found for %q", path)
		}
		return os.Open(exportPath) //nolint:gosec // G304: exportPath is emitted by go list -export
	})
	baseImpFrom, _ := baseImp.(types.ImporterFrom)
	tctx := types.NewContext()
	sizes := types.SizesFor("gc", runtime.GOARCH)

	checked := make([]checkedPackage, 0, len(targets))
	for _, pkg := range targets {
		files := make([]*ast.File, 0, len(pkg.CompiledGoFiles))
		for _, name := range pkg.CompiledGoFiles {
			if strings.HasSuffix(name, "_test.go") {
				continue
			}
			fullPath := name
			if !filepath.IsAbs(fullPath) {
				fullPath = filepath.Join(pkg.Dir, name)
			}
			f, err := parser.ParseFile(fset, fullPath, nil, parser.ParseComments)
			if err != nil {
				return nil, fmt.Errorf("parse %s: %w", fullPath, err)
			}
			files = append(files, f)
		}
		if len(files) == 0 {
			continue
		}

		info := &types.Info{
			Types:      make(map[ast.Expr]types.TypeAndValue),
			Defs:       make(map[*ast.Ident]types.Object),
			Uses:       make(map[*ast.Ident]types.Object),
			Selections: make(map[*ast.SelectorExpr]*types.Selection),
		}
		cfg := types.Config{
			Context:  tctx,
			Importer: &pkgImporter{base: baseImp, baseFrom: baseImpFrom, importMap: pkg.ImportMap},
			Sizes:    sizes,
		}
		if _, err := cfg.Check(pkg.ImportPath, fset, files, info); err != nil {
			return nil, fmt.Errorf("type-check %s: %w", pkg.ImportPath, err)
		}
		checked = append(checked, checkedPackage{pkg: pkg, files: files, info: info})
	}

	registered := make(map[funcKey]bool)
	chainParams := make(map[*types.Var]bool)
	chainHelpers := make(map[funcKey]bool)
	var candidates []candidate

	for _, cp := range checked {
		for _, file := range cp.files {
			for _, decl := range file.Decls {
				fd, ok := decl.(*ast.FuncDecl)
				if !ok {
					continue
				}
				fn, ok := cp.info.Defs[fd.Name].(*types.Func)
				if !ok || !fn.Exported() {
					continue
				}
				sig, ok := fn.Type().(*types.Signature)
				if !ok || !isCommandSignature(sig) {
					continue
				}
				if hasIgnoreUnregistered(fset, file, fd) {
					continue
				}
				candidates = append(candidates, candidate{
					key:  makeFuncKey(fn),
					name: fn.Name(),
					pos:  fset.Position(fd.Name.Pos()),
				})
			}

			ast.Inspect(file, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				sel := callSelector(call)
				if sel == nil {
					return true
				}
				fn := selectionFunc(cp.info, sel)
				if fn == nil {
					return true
				}
				if registrationMethods[sel.Sel.Name] && isCoreOrExtMethod(fn) {
					for _, arg := range call.Args {
						if argFn := resolveFuncObj(cp.info, arg); argFn != nil {
							registered[makeFuncKey(argFn)] = true
						}
					}
				}
				if sel.Sel.Name == "Chain" && isOrigoChainMethod(fn) && len(call.Args) > 0 {
					recordChainParam(cp.info, call.Args[0], chainParams, chainHelpers)
				}
				return true
			})
		}
	}

	if len(chainHelpers) > 0 {
		for _, cp := range checked {
			for _, file := range cp.files {
				for _, decl := range file.Decls {
					fd, ok := decl.(*ast.FuncDecl)
					if !ok || fd.Type.Params == nil || len(fd.Type.Params.List) == 0 {
						continue
					}
					fn, ok := cp.info.Defs[fd.Name].(*types.Func)
					if !ok || !chainHelpers[makeFuncKey(fn)] {
						continue
					}
					if len(fd.Type.Params.List[0].Names) > 0 {
						if v, ok := cp.info.Defs[fd.Type.Params.List[0].Names[0]].(*types.Var); ok {
							chainParams[v] = true
						}
					}
				}
			}
		}
	}

	var diags []diagnostic
	for _, c := range candidates {
		if registered[c.key] {
			continue
		}
		diags = append(diags, diagnostic{
			File:    relPath(baseDir, c.pos.Filename),
			Line:    c.pos.Line,
			Column:  c.pos.Column,
			Message: "unregistered origo command " + c.name,
		})
	}

	report := func(pos token.Position, msg string) {
		diags = append(diags, diagnostic{File: relPath(baseDir, pos.Filename), Line: pos.Line, Column: pos.Column, Message: msg})
	}
	for _, cp := range checked {
		for _, file := range cp.files {
			ast.Inspect(file, func(n ast.Node) bool {
				stmt, ok := n.(*ast.ExprStmt)
				if !ok {
					return true
				}
				call, ok := unwrapParen(stmt.X).(*ast.CallExpr)
				if !ok {
					return true
				}
				sel := callSelector(call)
				if sel == nil {
					return true
				}
				var msg string
				switch {
				case isDiscardedBranch(cp.info, sel):
					msg = "discarded origo branch (assign the result of .Branch() or chain from it)"
				case isUnclosedChainCall(cp.info, sel) && !usesChainParam(cp.info, call, chainParams):
					msg = "unclosed origo chain (missing .Command, .Branch, or .Handler)"
				default:
					return true
				}
				if !hasIgnoreComment(fset, file, stmt.Pos(), stmt.End(), "unclosed") {
					report(fset.Position(stmt.Pos()), msg)
				}
				return true
			})
			for _, ret := range resultReturns(cp.info, file) {
				report(fset.Position(ret.Pos()), "returns a core.Result call as error, which breaks error identity on Go 1.27.4: assign it to a local first")
			}
		}
	}

	slices.SortFunc(diags, func(a, b diagnostic) int {
		return cmp.Or(
			cmp.Compare(a.File, b.File),
			cmp.Compare(a.Line, b.Line),
			cmp.Compare(a.Column, b.Column),
			cmp.Compare(a.Message, b.Message),
		)
	})
	return diags, nil
}

func loadPackages(ctx context.Context, dir string, patterns []string) ([]listPackage, map[string]string, error) {
	args := make([]string, 0, 6+len(patterns))
	args = append(args, "list", "-deps", "-export", "-compiled", "-json", "--")
	args = append(args, patterns...)

	cmd := exec.CommandContext(ctx, "go", args...) //nolint:gosec // G204: invokes go list with CLI package patterns after --
	if dir != "" {
		cmd.Dir = dir
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, nil, fmt.Errorf("go list: %w", err)
	}
	if err := cmd.Start(); err != nil {
		return nil, nil, fmt.Errorf("go list: %w", err)
	}
	targets, exports, decodeErr := decodeList(stdout)
	_, _ = io.Copy(io.Discard, stdout) // after a decode error, let go list finish writing
	if err := cmd.Wait(); err != nil {
		if msg := strings.TrimSpace(stderr.String()); msg != "" {
			return nil, nil, fmt.Errorf("go list: %w: %s", err, msg)
		}
		return nil, nil, fmt.Errorf("go list: %w", err)
	}
	if decodeErr != nil {
		return nil, nil, decodeErr
	}
	return targets, exports, nil
}

func decodeList(r io.Reader) ([]listPackage, map[string]string, error) {
	exports := make(map[string]string)
	var targets []listPackage
	seen := make(map[string]bool)
	dec := jsontext.NewDecoder(r)
	for {
		var pkg listPackage
		err := json.UnmarshalDecode(dec, &pkg)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, nil, fmt.Errorf("decode go list output: %w", err)
		}
		if pkg.ForTest != "" {
			continue
		}
		if pkg.Export != "" {
			exports[pkg.ImportPath] = pkg.Export
		}
		if len(pkg.Match) == 0 {
			continue
		}
		if pkg.Error != nil {
			return nil, nil, fmt.Errorf("%s: %s", pkg.ImportPath, pkg.Error.Err)
		}
		if !seen[pkg.ImportPath] {
			seen[pkg.ImportPath] = true
			targets = append(targets, pkg)
		}
	}
	return targets, exports, nil
}

func resolveBaseDir(dir string) string {
	base := dir
	if base == "" {
		wd, err := os.Getwd()
		if err != nil {
			return ""
		}
		base = wd
	}
	abs, err := filepath.Abs(base)
	if err != nil {
		return base
	}
	return abs
}

func relPath(baseDir, filename string) string {
	if baseDir == "" {
		return filepath.ToSlash(filename)
	}
	rel, err := filepath.Rel(baseDir, filename)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return filepath.ToSlash(filename)
	}
	return filepath.ToSlash(rel)
}

func isCommandSignature(sig *types.Signature) bool {
	if sig.Variadic() || sig.Params().Len() != 2 || sig.Results().Len() != 2 {
		return false
	}
	return isContextType(sig.Params().At(0).Type()) && isCoreResultType(sig.Results().At(1).Type())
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
