package check

import (
	"go/ast"
	"go/constant"
	"go/token"
	"go/types"
	"reflect"
	"strconv"
	"strings"

	"github.com/go-origo/origo/internal/dbmeta"
)

const (
	dbPkgPath    = "github.com/go-origo/origo/database"
	modelPkgPath = "github.com/go-origo/origo/database/model"
	planPkgPath  = "github.com/go-origo/origo/database/internal/plan"
)

// builderModifiers return a new Builder; discarding their result is a bug.
var builderModifiers = map[string]bool{
	"Where": true, "OrderBy": true, "OrderByDesc": true, "Latest": true, "Oldest": true,
	"Limit": true, "Offset": true, "ForUpdate": true, "ForShare": true, "SkipLocked": true,
	"Select": true, "AllowGlobal": true, "SelectAs": true, "SelectCount": true, "SelectSum": true,
	"Distinct": true, "Join": true, "LeftJoin": true, "RightJoin": true, "CrossJoin": true,
	"GroupBy": true, "Having": true, "Union": true, "UnionAll": true,
	"WithTrashed": true, "OnlyTrashed": true, "Scope": true, "With": true, "WithQuery": true,
	"Has": true, "DoesntHave": true, "WhereHas": true, "WithCount": true,
}

var orderMethods = map[string]bool{"OrderBy": true, "OrderByDesc": true, "Latest": true, "Oldest": true}

// columnPredicates take a column name first; comparisons may take db.Col second.
var columnPredicates = map[string]bool{
	"Eq": true, "Ne": true, "GT": true, "GTE": true, "LT": true, "LTE": true,
	"IsNull": true, "NotNull": true, "In": true, "NotIn": true, "Between": true, "NotBetween": true,
	"Like": true, "Contains": true, "StartsWith": true, "EndsWith": true,
	"InQuery": true, "NotInQuery": true,
}

type dbFinding struct {
	pos token.Pos
	msg string
	// code is the finding's Code; empty means CodeModel.
	code string
	// ignore names the //origo:ignore kind that silences the finding on the
	// call spanning pos to end, when it has one.
	ignore string
	end    token.Pos
}

// modelInfo is a model's metadata as the runtime would compile it. ok is
// false when the runtime would reject the type, which it reports itself.
type modelInfo struct {
	m         *dbmeta.Model
	name      string
	ok        bool
	tableKnow bool
	// errs are the errors the runtime would report for the type, shown
	// once at its first use as a model.
	errs     []error
	reported bool
	// targets are the related named types, by dbmeta.Field.Target key.
	targets map[string]*types.Named
}

type dbChecker struct {
	info   *types.Info
	models map[*types.Named]*modelInfo
	out    []dbFinding
}

// builderOf returns the package path of a db.Builder or model.Builder[T]
// receiver and T's named type, if t is one.
func builderOf(t types.Type) (string, *types.Named, bool) {
	if p, ok := t.(*types.Pointer); ok {
		t = p.Elem()
	}
	named, ok := types.Unalias(t).(*types.Named)
	if !ok {
		return "", nil, false
	}
	obj := named.Origin().Obj()
	if obj.Pkg() == nil || obj.Name() != "Builder" {
		return "", nil, false
	}
	switch obj.Pkg().Path() {
	case dbPkgPath:
		return dbPkgPath, nil, true
	case modelPkgPath:
		if named.TypeArgs().Len() == 1 {
			arg, _ := types.Unalias(named.TypeArgs().At(0)).(*types.Named)
			return modelPkgPath, arg, true
		}
	}
	return "", nil, false
}

func (c *dbChecker) builderCall(call *ast.CallExpr) (string, string, *types.Named, bool) {
	sel := callSelector(call)
	if sel == nil {
		return "", "", nil, false
	}
	s := c.info.Selections[sel]
	if s == nil || s.Kind() != types.MethodVal {
		return "", "", nil, false
	}
	pkg, model, ok := builderOf(s.Recv())
	return sel.Sel.Name, pkg, model, ok
}

// dbFindings reports misspelled model columns in constant arguments and
// discarded builder results in file.
func dbFindings(info *types.Info, file *ast.File, models map[*types.Named]*modelInfo) []dbFinding {
	c := &dbChecker{info: info, models: models}
	ast.Inspect(file, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.ExprStmt:
			call, ok := unwrapParen(n.X).(*ast.CallExpr)
			if !ok {
				return true
			}
			if name, pkg, model, ok := c.builderCall(call); ok && builderModifiers[name] {
				what := "db.Builder"
				if pkg == modelPkgPath {
					what = "model.Builder"
					if model != nil {
						what += "[" + model.Obj().Name() + "]"
					}
				}
				c.out = append(c.out, dbFinding{pos: call.Pos(), code: CodeDiscardedBuilder, msg: "discarded " + what + "." + name + " result"})
			}
		case *ast.CallExpr:
			if c.rawSQL(n) || c.modelFunc(n) {
				return true
			}
			name, pkg, model, ok := c.builderCall(n)
			if !ok || pkg != modelPkgPath || model == nil {
				return true
			}
			mi := c.model(model)
			if !c.use(mi, n.Pos()) {
				return true
			}
			switch {
			case name == "Where":
				for _, a := range n.Args {
					c.predicate(mi, a)
				}
			case orderMethods[name] && len(n.Args) == 1:
				c.column(mi, n.Args[0])
			case name == "With":
				for _, a := range n.Args {
					c.relPath(mi, a)
				}
			case name == "WithQuery" && len(n.Args) == 2:
				if target := c.relPath(mi, n.Args[0]); target != nil {
					if _, u, ok := builderOf(c.info.TypeOf(n.Args[1])); ok && u != nil && c.model(u) != target {
						c.out = append(c.out, dbFinding{pos: n.Args[1].Pos(), msg: "WithQuery takes a model.Builder[" + target.name + "], not model.Builder[" + u.Obj().Name() + "]"})
					}
				}
			case (name == "Has" || name == "DoesntHave") && len(n.Args) > 0:
				c.relPath(mi, n.Args[0])
			case name == "WhereHas" && len(n.Args) > 0:
				if target := c.relPath(mi, n.Args[0]); target != nil {
					for _, a := range n.Args[1:] {
						c.predicate(target, a)
					}
				}
			case name == "WithCount":
				for _, a := range n.Args {
					rel, ok := constString(c.info, a)
					if !ok || c.edge(mi, a, rel) == nil {
						continue
					}
					if _, ok := mi.m.Count(rel); !ok {
						c.out = append(c.out, dbFinding{pos: a.Pos(), msg: mi.name + " has no field tagged model:\"count=" + rel + "\" for WithCount"})
					}
				}
			case (name == "Increment" || name == "Decrement") && len(n.Args) == 3:
				c.column(mi, n.Args[1])
			case name == "Update" && len(n.Args) == 2:
				c.valueKeys(mi, n.Args[1])
			}
		}
		return true
	})
	return c.out
}

// rawSQL reports a db.Raw call whose SQL is not a constant expression, since
// a fragment is trusted text that values must reach through placeholders,
// and whether call is a db.Raw call.
func (c *dbChecker) rawSQL(call *ast.CallExpr) bool {
	sel := callSelector(call)
	if sel == nil {
		return false
	}
	fn := selectionFunc(c.info, sel)
	if fn == nil || fn.Pkg() == nil || fn.Pkg().Path() != dbPkgPath || fn.Name() != "Raw" || len(call.Args) == 0 {
		return false
	}
	if _, ok := constString(c.info, call.Args[0]); !ok {
		c.out = append(c.out, dbFinding{
			pos:    call.Args[0].Pos(),
			code:   CodeRawSQL,
			msg:    "db.Raw SQL is not a constant: pass values as ? arguments (opt out with //origo:ignore raw)",
			ignore: "raw",
			end:    call.End(),
		})
	}
	return true
}

// use reports the errors of a type the runtime rejects as a model, once,
// and whether its metadata can be checked.
func (c *dbChecker) use(mi *modelInfo, pos token.Pos) bool {
	if !mi.reported && len(mi.errs) > 0 {
		mi.reported = true
		for _, err := range mi.errs {
			c.out = append(c.out, dbFinding{pos: pos, msg: err.Error()})
		}
	}
	return mi.ok
}

// modelFunc checks a call of a generic function of package model, such as
// model.Load or model.Increment, against its record type, and reports
// whether call is one.
func (c *dbChecker) modelFunc(call *ast.CallExpr) bool {
	var id *ast.Ident
	switch f := unwrapIndex(call.Fun).(type) {
	case *ast.SelectorExpr:
		id = f.Sel
	case *ast.Ident:
		id = f
	default:
		return false
	}
	fn, ok := c.info.Uses[id].(*types.Func)
	if !ok || fn.Pkg() == nil || fn.Pkg().Path() != modelPkgPath {
		return false
	}
	inst, ok := c.info.Instances[id]
	if !ok || inst.TypeArgs.Len() == 0 {
		return false
	}
	named, ok := types.Unalias(inst.TypeArgs.At(0)).(*types.Named)
	if !ok {
		return true
	}
	mi := c.model(named)
	if !c.use(mi, call.Pos()) {
		return true
	}
	args := call.Args
	switch fn.Name() {
	case "Load", "LoadMissing", "LoadMany":
		for _, a := range args[min(2, len(args)):] {
			c.relPath(mi, a)
		}
	case "Increment", "Decrement":
		if len(args) == 4 {
			c.column(mi, args[2])
		}
	case "Update":
		if len(args) == 3 {
			c.valueKeys(mi, args[2])
		}
	case "FirstOrCreate":
		for _, a := range args[min(1, len(args)):] {
			c.valueKeys(mi, a)
		}
	case "Upsert":
		for _, a := range args[min(2, len(args)):] {
			c.upsertOption(mi, a)
		}
	case "Associate":
		if len(args) == 3 {
			c.relName(mi, args[1])
		}
	case "CreateRelated", "Attach", "Detach", "Sync":
		if len(args) >= 3 {
			c.relName(mi, args[2])
		}
	}
	return true
}

// valueKeys checks the constant keys of a db.Values literal.
func (c *dbChecker) valueKeys(mi *modelInfo, e ast.Expr) {
	lit, ok := unwrapParen(e).(*ast.CompositeLit)
	if !ok {
		return
	}
	for _, el := range lit.Elts {
		if kv, ok := el.(*ast.KeyValueExpr); ok {
			c.column(mi, kv.Key)
		}
	}
}

// upsertOption checks the columns of a direct db.Conflict or
// db.UpdateColumns call.
func (c *dbChecker) upsertOption(mi *modelInfo, e ast.Expr) {
	call, ok := unwrapParen(e).(*ast.CallExpr)
	if !ok {
		return
	}
	fn := resolveFuncObj(c.info, call.Fun)
	if fn == nil || fn.Pkg() == nil || fn.Pkg().Path() != dbPkgPath || fn.Name() != "Conflict" && fn.Name() != "UpdateColumns" {
		return
	}
	for _, a := range call.Args {
		c.column(mi, a)
	}
}

// relName checks a constant name of one direct relationship.
func (c *dbChecker) relName(mi *modelInfo, e ast.Expr) {
	if name, ok := constString(c.info, e); ok {
		c.edge(mi, e, name)
	}
}

// predicate walks direct db predicate calls; anything else is dynamic and
// left to the runtime check.
func (c *dbChecker) predicate(mi *modelInfo, e ast.Expr) {
	call, ok := unwrapParen(e).(*ast.CallExpr)
	if !ok {
		return
	}
	fn := resolveFuncObj(c.info, unwrapIndex(call.Fun))
	if fn == nil || fn.Pkg() == nil || fn.Pkg().Path() != dbPkgPath {
		return
	}
	switch name := fn.Name(); {
	case name == "And" || name == "Or" || name == "Not":
		for _, a := range call.Args {
			c.predicate(mi, a)
		}
	case columnPredicates[name] && len(call.Args) > 0:
		c.column(mi, call.Args[0])
		if len(call.Args) == 2 {
			if col, ok := unwrapParen(call.Args[1]).(*ast.CallExpr); ok {
				if f := resolveFuncObj(c.info, col.Fun); f != nil && f.Pkg() != nil && f.Pkg().Path() == dbPkgPath && f.Name() == "Col" && len(col.Args) == 1 {
					c.column(mi, col.Args[0])
				}
			}
		}
	}
}

func unwrapIndex(e ast.Expr) ast.Expr {
	switch x := unwrapParen(e).(type) {
	case *ast.IndexExpr:
		return x.X
	case *ast.IndexListExpr:
		return x.X
	}
	return e
}

func constString(info *types.Info, e ast.Expr) (string, bool) {
	tv, ok := info.Types[e]
	if !ok || tv.Value == nil || tv.Value.Kind() != constant.String {
		return "", false
	}
	return constant.StringVal(tv.Value), true
}

// relPath checks a constant dot path of relationships and returns the model
// it ends on, or nil when unknown or dynamic.
func (c *dbChecker) relPath(mi *modelInfo, e ast.Expr) *modelInfo {
	path, ok := constString(c.info, e)
	if !ok {
		return nil
	}
	for seg := range strings.SplitSeq(path, ".") {
		edge := c.edge(mi, e, seg)
		if edge == nil {
			return nil
		}
		target := mi.targets[edge.Target]
		if target == nil {
			return nil
		}
		if mi = c.model(target); !mi.ok {
			return nil
		}
	}
	return mi
}

// edge reports a relationship name the model lacks.
func (c *dbChecker) edge(mi *modelInfo, e ast.Expr, name string) *dbmeta.Edge {
	if edge, ok := mi.m.Edge(name); ok {
		return edge
	}
	msg := mi.name + " has no relationship " + strconv.Quote(name)
	if s := dbmeta.Suggest(name, mi.m.EdgeNames()); s != "" {
		msg += " (did you mean " + strconv.Quote(s) + "?)"
	}
	c.out = append(c.out, dbFinding{pos: e.Pos(), msg: msg})
	return nil
}

// column checks a constant column name against the model.
func (c *dbChecker) column(mi *modelInfo, e ast.Expr) {
	tv, ok := c.info.Types[e]
	if !ok || tv.Value == nil || tv.Value.Kind() != constant.String {
		return
	}
	name := constant.StringVal(tv.Value)
	qual, col, qualified := strings.Cut(name, ".")
	if !qualified {
		col = name
	}
	if !dbmeta.ValidIdent(col) || qualified && !dbmeta.ValidIdent(qual) {
		c.out = append(c.out, dbFinding{pos: e.Pos(), msg: "invalid column name " + strconv.Quote(name)})
		return
	}
	if qualified && mi.tableKnow && qual != mi.m.Table {
		c.out = append(c.out, dbFinding{pos: e.Pos(), msg: mi.name + " query cannot use column " + strconv.Quote(name) + " of another table"})
		return
	}
	if _, ok := mi.m.Lookup(col); ok {
		return
	}
	msg := mi.name + " has no column " + strconv.Quote(col)
	if s := dbmeta.Suggest(col, mi.m.Names()); s != "" {
		msg += " (did you mean " + strconv.Quote(s) + "?)"
	}
	c.out = append(c.out, dbFinding{pos: e.Pos(), msg: msg})
}

func (c *dbChecker) model(named *types.Named) *modelInfo {
	if mi, ok := c.models[named]; ok {
		return mi
	}
	mi := &modelInfo{name: named.Obj().Name()}
	c.models[named] = mi
	s, tableKnown, ok := structOfNamed(named)
	if !ok {
		return mi
	}
	m, errs := dbmeta.Compile(s)
	if len(errs) == 0 {
		errs = m.CheckModel()
	}
	if len(errs) > 0 {
		mi.errs = errs
		return mi
	}
	mi.m, mi.ok, mi.tableKnow = m, true, tableKnown
	mi.targets = map[string]*types.Named{}
	st := named.Underlying().(*types.Struct)
	for i := range st.NumFields() {
		if n, ok := types.Unalias(elem(st.Field(i).Type())).(*types.Named); ok {
			mi.targets[typeKey(n)] = n
		}
	}
	return mi
}

// structOfNamed adapts a go/types struct to dbmeta, as the runtime adapts a
// reflect.Type. TableName cannot run here, so a type with one has an unknown
// table.
func structOfNamed(named *types.Named) (*dbmeta.Struct, bool, bool) {
	st, ok := named.Underlying().(*types.Struct)
	if !ok {
		return nil, false, false
	}
	s := &dbmeta.Struct{Name: named.Obj().Name(), Key: typeKey(named)}
	tableKnown := true
	if obj, _, _ := types.LookupFieldOrMethod(named, false, named.Obj().Pkg(), "TableName"); obj != nil {
		if _, isFunc := obj.(*types.Func); isFunc {
			s.Table, s.HasTable, tableKnown = "unknown", true, false
		}
	}
	s.Fields = fieldsOf(st)
	ms := types.NewMethodSet(types.NewPointer(named))
	for _, h := range dbmeta.Hooks {
		sel := ms.Lookup(named.Obj().Pkg(), h)
		if sel == nil {
			continue
		}
		if s.Methods == nil {
			s.Methods = map[string]bool{}
		}
		sig, _ := sel.Type().(*types.Signature)
		s.Methods[h] = sig != nil && sig.Params().Len() == 1 && sig.Results().Len() == 1 &&
			isNamed(sig.Params().At(0).Type(), "context", "Context") && isNamed(sig.Results().At(0).Type(), "", "error")
	}
	return s, tableKnown, true
}

func fieldsOf(st *types.Struct) []dbmeta.Field {
	out := make([]dbmeta.Field, 0, st.NumFields())
	for i := range st.NumFields() {
		v := st.Field(i)
		tag := reflect.StructTag(st.Tag(i))
		f := dbmeta.Field{Name: v.Name(), Index: i, Exported: v.Exported(), Anonymous: v.Embedded()}
		f.DB, f.HasDB = tag.Lookup("db")
		f.Model, f.HasModel = tag.Lookup("model")
		t := v.Type()
		switch {
		case isScalarType(t):
			f.Kind = dbmeta.Scalar
		case isPtr(t) && isScalarType(elem(t)):
			f.Kind, f.Nullable = dbmeta.Scalar, true
			t = elem(t)
		case isStruct(t):
			f.Kind = dbmeta.StructValue
			if f.Exported && (!f.HasDB || f.DB != "-") {
				f.Elem = &dbmeta.Struct{Fields: fieldsOf(t.Underlying().(*types.Struct))}
			}
		case isPtr(t) && isStruct(elem(t)):
			f.Kind = dbmeta.StructPtr
		case isSlice(t) && isStruct(elem(t)):
			f.Kind = dbmeta.StructSlice
		default:
			f.Kind = dbmeta.Other
		}
		if f.Kind == dbmeta.StructPtr || f.Kind == dbmeta.StructSlice {
			target := elem(t)
			f.Target, f.TargetName = typeKey(target), typeName(target)
		}
		f.Type = types.TypeString(t, func(p *types.Package) string { return p.Name() })
		f.Time = isNamed(t, "time", "Time")
		f.SoftDelete = isNamed(t, planPkgPath, "DeletedAt")
		f.Encrypted = isEncrypted(t)
		if b, ok := t.Underlying().(*types.Basic); ok && f.Kind == dbmeta.Scalar {
			switch b.Kind() {
			case types.Int, types.Int8, types.Int16, types.Int32, types.Int64:
				f.SignedInt = true
			}
		}
		out = append(out, f)
	}
	return out
}

func elem(t types.Type) types.Type {
	switch x := t.Underlying().(type) {
	case *types.Pointer:
		return x.Elem()
	case *types.Slice:
		return x.Elem()
	}
	return t
}

func isPtr(t types.Type) bool   { _, ok := t.Underlying().(*types.Pointer); return ok }
func isSlice(t types.Type) bool { _, ok := t.Underlying().(*types.Slice); return ok }
func isStruct(t types.Type) bool {
	_, ok := t.Underlying().(*types.Struct)
	return ok && !isScalarType(t)
}

// isNamed reports whether t is the named type pkg.name; pkg "" is the
// universe scope, for error.
func isNamed(t types.Type, pkg, name string) bool {
	n, ok := types.Unalias(t).(*types.Named)
	if !ok || n.Obj().Name() != name {
		return false
	}
	if n.Obj().Pkg() == nil {
		return pkg == ""
	}
	return n.Obj().Pkg().Path() == pkg
}

// isScalarType mirrors plan.IsScalar: basic kinds, time.Time, []byte, and
// driver.Valuer or pointer sql.Scanner implementations.
func isScalarType(t types.Type) bool {
	if isNamed(t, "database/sql", "RawBytes") {
		return false
	}
	if isNamed(t, "time", "Time") {
		return true
	}
	if s, ok := t.Underlying().(*types.Slice); ok {
		if b, ok := s.Elem().Underlying().(*types.Basic); ok && b.Kind() == types.Byte {
			_, named := types.Unalias(t).(*types.Named)
			return !named || isValuer(t) || isScanner(t)
		}
	}
	if isValuer(t) || isScanner(t) {
		return true
	}
	b, ok := t.Underlying().(*types.Basic)
	return ok && b.Info()&(types.IsBoolean|types.IsInteger|types.IsFloat|types.IsString) != 0 && b.Info()&types.IsComplex == 0
}

// method returns the signature of t's method name, on *t when ptr.
func method(t types.Type, ptr bool, name string) *types.Signature {
	if ptr {
		t = types.NewPointer(t)
	}
	ms := types.NewMethodSet(t)
	for i := range ms.Len() {
		if ms.At(i).Obj().Name() == name {
			sig, _ := ms.At(i).Type().(*types.Signature)
			return sig
		}
	}
	return nil
}

// isValuer reports whether t has Value() (driver.Value, error).
func isValuer(t types.Type) bool {
	sig := method(t, false, "Value")
	return sig != nil && sig.Params().Len() == 0 && sig.Results().Len() == 2 &&
		isNamed(sig.Results().At(0).Type(), "database/sql/driver", "Value") && isNamed(sig.Results().At(1).Type(), "", "error")
}

// isScanner reports whether *t has Scan(any) error.
func isScanner(t types.Type) bool {
	sig := method(t, true, "Scan")
	if sig == nil || sig.Params().Len() != 1 || sig.Results().Len() != 1 || !isNamed(sig.Results().At(0).Type(), "", "error") {
		return false
	}
	iface, ok := types.Unalias(sig.Params().At(0).Type()).(*types.Interface)
	return ok && iface.Empty()
}

// isEncrypted mirrors channel.IsEncrypted: a hash.Encrypted, known by its
// methods.
func isEncrypted(t types.Type) bool {
	enc, dec := method(t, true, "EncryptColumn"), method(t, true, "DecryptColumn")
	return enc != nil && dec != nil && enc.Params().Len() == 1 && dec.Params().Len() == 2
}

func typeKey(t types.Type) string { return types.TypeString(t, nil) }

func typeName(t types.Type) string {
	if n, ok := types.Unalias(t).(*types.Named); ok {
		return n.Obj().Name()
	}
	return ""
}
