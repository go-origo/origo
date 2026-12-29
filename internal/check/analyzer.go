package check

import (
	"cmp"
	"context"
	"fmt"
	"go/ast"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
)

const (
	corePkgPath = "github.com/go-origo/origo/core"
	aiPkgPath   = "github.com/go-origo/origo/ai"
)

var registrationMethods = map[string]bool{
	"Command":   true,
	"Stream":    true,
	"Subscribe": true,
	"Resolver":  true,
	"With":      true,
	"WithHTTP":  true,
	"WithCLI":   true,
	"WithMCP":   true,
	"WithCRON":  true,
	"WithWS":    true,
	"WithGRPC":  true,
	"WithQUEUE": true,
}

var chainBuilderMethods = map[string]bool{
	"HTTP":      true,
	"CLI":       true,
	"MCP":       true,
	"CRON":      true,
	"WS":        true,
	"GRPC":      true,
	"QUEUE":     true,
	"ON":        true,
	"ONQUEUED":  true,
	"Doc":       true,
	"Set":       true,
	"With":      true,
	"WithHTTP":  true,
	"WithCLI":   true,
	"WithMCP":   true,
	"WithCRON":  true,
	"WithWS":    true,
	"WithGRPC":  true,
	"WithQUEUE": true,
	"Before":    true,
	"Timeout":   true,
	"Chain":     true,
}

var chainCloserMethods = map[string]bool{
	"Command":   true,
	"Stream":    true,
	"Branch":    true,
	"Handler":   true,
	"Subscribe": true,
}

// Diagnostic is one finding, at a position relative to the analyzed directory.
type Diagnostic struct {
	Code     string   `json:"code"`
	Severity Severity `json:"severity"`
	Tags     []string `json:"tags,omitzero"`
	File     string   `json:"file,omitzero"`
	Line     int      `json:"line,omitzero"`
	Column   int      `json:"column,omitzero"`
	Message  string   `json:"message"`
}

// String is "file:line: message".
func (d Diagnostic) String() string {
	return fmt.Sprintf("%s:%d: %s", d.File, d.Line, d.Message)
}

func newDiagnostic(code string, pos token.Position, baseDir, msg string) Diagnostic {
	return Diagnostic{
		Code: code, Severity: SeverityError, Tags: tagsOf[code],
		File: relPath(baseDir, pos.Filename), Line: pos.Line, Column: pos.Column, Message: msg,
	}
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

// Analyze type-checks the packages patterns name in dir, with the Go toolchain, and
// reports the origo mistakes it finds, sorted by position. Every finding of the
// analyzer is an error. It runs go list, so use it on modules you trust.
func Analyze(ctx context.Context, dir string, patterns ...string) ([]Diagnostic, error) {
	loaded, err := typeCheck(ctx, dir, patterns)
	if err != nil || loaded == nil {
		return nil, err
	}
	fset, checked, all, baseDir := loaded.fset, loaded.checked, loaded.all, resolveBaseDir(dir)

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
				if registrationMethods[sel.Sel.Name] && isCoreOrExtMethod(fn) || isAIFunction(fn) {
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

	var diags []Diagnostic
	for _, c := range candidates {
		if registered[c.key] {
			continue
		}
		diags = append(diags, newDiagnostic(CodeUnregistered, c.pos, baseDir, "unregistered origo command "+c.name))
	}

	models := make(map[*types.Named]*modelInfo)
	mods := &modulePackages{pkgs: all, cache: map[string]bool{}}
	report := func(code string, pos token.Position, msg string) {
		diags = append(diags, newDiagnostic(code, pos, baseDir, msg))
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
				var code, msg string
				switch {
				case isDiscardedBranch(cp.info, sel):
					code, msg = CodeDiscardedBranch, "discarded origo branch (assign the result of .Branch() or chain from it)"
				case isUnclosedChainCall(cp.info, sel) && !usesChainParam(cp.info, call, chainParams):
					code, msg = CodeUnclosedChain, "unclosed origo chain (missing .Command, .Stream, .Branch, or .Handler)"
				default:
					return true
				}
				if !hasIgnoreComment(fset, file, stmt.Pos(), stmt.End(), "unclosed") {
					report(code, fset.Position(stmt.Pos()), msg)
				}
				return true
			})
			for _, ret := range resultReturns(cp.info, file) {
				report(CodeResultIdentity, fset.Position(ret.Pos()), "returns a core.Result call as error, which breaks error identity on Go 1.27.4: assign it to a local first")
			}
			for _, f := range slices.Concat(dbFindings(cp.info, file, models), backgroundToModuleCalls(cp.info, file, mods)) {
				if f.ignore != "" && hasIgnoreComment(fset, file, f.pos, f.end, f.ignore) {
					continue
				}
				report(cmp.Or(f.code, CodeModel), fset.Position(f.pos), f.msg)
			}
			for _, call := range reentrantHookCalls(cp.info, file) {
				report(CodeReentrantHook, fset.Position(call.Pos()), "calls Build, Commands, or web.Spec inside an OnBuild/OnOpenAPI hook, which deadlocks: use the hook's argument instead")
			}
		}
	}

	slices.SortFunc(diags, func(a, b Diagnostic) int {
		return cmp.Or(
			cmp.Compare(a.File, b.File),
			cmp.Compare(a.Line, b.Line),
			cmp.Compare(a.Column, b.Column),
			cmp.Compare(a.Message, b.Message),
		)
	})
	return diags, nil
}

// loadedPackages are the type-checked packages of a pattern list.
type loadedPackages struct {
	fset    *token.FileSet
	checked []checkedPackage
	all     map[string]listPackage
}

// typeCheck loads and type-checks the non-test files of the packages patterns
// name in dir. It returns nil when they name none.
func typeCheck(ctx context.Context, dir string, patterns []string) (*loadedPackages, error) {
	targets, exports, all, err := loadPackages(ctx, dir, patterns)
	if err != nil || len(targets) == 0 {
		return nil, err
	}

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
			Instances:  make(map[*ast.Ident]types.Instance),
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
	return &loadedPackages{fset: fset, checked: checked, all: all}, nil
}
