package check

import (
	"cmp"
	"context"
	"errors"
	"go/token"
	"go/types"
	"slices"
	"strings"

	"github.com/go-origo/origo/internal/dbmeta"
)

// Model is a database model as the runtime maps it, read from the source.
type Model struct {
	// Name is the type qualified by its package name, such as models.Post.
	Name    string `json:"name"`
	Package string `json:"package"`
	File    string `json:"file"`
	Line    int    `json:"line"`
	// Table is empty when a TableName method chooses it at run time.
	Table     string          `json:"table"`
	Columns   []ModelColumn   `json:"columns"`
	Relations []ModelRelation `json:"relations"`
	Counts    []ModelCount    `json:"counts"`
	Hooks     []string        `json:"hooks"`
	// Errors are why the runtime would reject the model.
	Errors []string `json:"errors,omitzero"`
}

// ModelColumn is one mapped column.
type ModelColumn struct {
	Name     string `json:"name"`
	Field    string `json:"field"`
	Type     string `json:"type"`
	Nullable bool   `json:"nullable,omitzero"`
	// Key is "primary" for the primary key, "primary, generated" when the
	// database generates it from a zero value.
	Key string `json:"key,omitzero"`
	// Role is created_at, updated_at or deleted_at for a column the model
	// keeps itself.
	Role    string `json:"role,omitzero"`
	Default bool   `json:"default,omitzero"`
	JSON    bool   `json:"json,omitzero"`
}

// ModelRelation is one relationship field, with the keys the runtime uses.
type ModelRelation struct {
	Name       string `json:"name"`
	Field      string `json:"field"`
	Kind       string `json:"kind"`
	Model      string `json:"model"`
	ForeignKey string `json:"foreignKey,omitzero"`
	OwnerKey   string `json:"ownerKey,omitzero"`
	LocalKey   string `json:"localKey,omitzero"`
	Pivot      string `json:"pivot,omitzero"`
	PivotKeys  string `json:"pivotKeys,omitzero"`
}

// ModelCount is a field that WithCount fills.
type ModelCount struct {
	Field    string `json:"field"`
	Relation string `json:"relation"`
}

// Models type-checks the packages patterns name in dir and describes their
// database models, sorted by name: the struct types given to a generic
// function or type of database/model or database/factory, those declared
// there with a db or model tag, and the exported structs of a package named
// models. It runs go list, so use it on modules you trust.
func Models(ctx context.Context, dir string, patterns ...string) ([]Model, error) {
	loaded, err := typeCheck(ctx, dir, patterns)
	if err != nil || loaded == nil {
		return nil, err
	}
	baseDir := resolveBaseDir(dir)
	// A type checked from source and imported from export data by another
	// package are two *types.Named: keep one per type, the source one first.
	found := map[string]*types.Named{}
	add := func(n *types.Named, source bool) {
		if _, ok := found[typeKey(n)]; !ok || source {
			found[typeKey(n)] = n
		}
	}
	for _, cp := range loaded.checked {
		for id, inst := range cp.info.Instances {
			if obj := cp.info.Uses[id]; obj == nil || obj.Pkg() == nil || !modelPackages[obj.Pkg().Path()] {
				continue
			}
			for t := range inst.TypeArgs.Types() {
				if n, ok := types.Unalias(t).(*types.Named); ok && isStruct(n) && n.TypeParams().Len() == 0 {
					add(n.Origin(), false)
				}
			}
		}
		for _, obj := range cp.info.Defs {
			if tn, ok := obj.(*types.TypeName); ok && !tn.IsAlias() && tn.Parent() == tn.Pkg().Scope() {
				if n, ok := tn.Type().(*types.Named); ok && n.TypeParams().Len() == 0 && isStruct(n) &&
					(tagged(n) && !patchShape(n) || tn.Exported() && tn.Pkg().Name() == "models") {
					add(n, true)
				}
			}
		}
	}
	c := &dbChecker{models: map[*types.Named]*modelInfo{}}
	out := make([]Model, 0, len(found))
	for _, n := range found {
		out = append(out, describe(c, n, loaded.fset, baseDir))
	}
	slices.SortFunc(out, func(a, b Model) int { return cmp.Or(cmp.Compare(a.Name, b.Name), cmp.Compare(a.Package, b.Package)) })
	return out, nil
}

// modelPackages take models as type arguments.
var modelPackages = map[string]bool{modelPkgPath: true, "github.com/go-origo/origo/database/factory": true}

// patchShape reports whether every field of a struct type is a core.Sometimes,
// as in the patch model.Patch takes: its db tags name columns of a model, but
// it is not one.
func patchShape(n *types.Named) bool {
	st, ok := n.Underlying().(*types.Struct)
	if !ok || st.NumFields() == 0 {
		return false
	}
	for i := range st.NumFields() {
		f, ok := types.Unalias(st.Field(i).Type()).(*types.Named)
		if !ok || f.Obj().Pkg() == nil || f.Obj().Pkg().Path() != corePkgPath || f.Obj().Name() != "Sometimes" {
			return false
		}
	}
	return true
}

// tagged reports whether a struct type has a field with a db or model tag.
func tagged(n *types.Named) bool {
	st, ok := n.Underlying().(*types.Struct)
	if !ok {
		return false
	}
	for i := range st.NumFields() {
		tag := st.Tag(i)
		if strings.Contains(tag, `db:"`) || strings.Contains(tag, `model:"`) {
			return true
		}
	}
	return false
}

func qualified(n *types.Named) string {
	if n.Obj().Pkg() == nil {
		return n.Obj().Name()
	}
	return n.Obj().Pkg().Name() + "." + n.Obj().Name()
}

func describe(c *dbChecker, n *types.Named, fset *token.FileSet, baseDir string) Model {
	pos := fset.Position(n.Obj().Pos())
	out := Model{
		Name: qualified(n), Package: n.Obj().Pkg().Path(), File: relPath(baseDir, pos.Filename), Line: pos.Line,
		Columns: []ModelColumn{}, Relations: []ModelRelation{}, Counts: []ModelCount{}, Hooks: []string{},
	}
	mi := c.model(n)
	if !mi.ok {
		for _, err := range mi.errs {
			out.Errors = append(out.Errors, err.Error())
		}
		if len(out.Errors) == 0 {
			out.Errors = []string{"not a struct the runtime can map"}
		}
		return out
	}
	// BindEdges fills the keys in place: bind a copy, never the cached model.
	m := *mi.m
	m.Edges = slices.Clone(m.Edges)
	for _, err := range m.BindEdges(func(key string) (*dbmeta.Model, error) {
		t := mi.targets[key]
		if t == nil {
			return nil, errors.New("not a named struct")
		}
		peer := c.model(t)
		if !peer.ok {
			if len(peer.errs) > 0 {
				return nil, peer.errs[0]
			}
			return nil, errors.New("not a struct the runtime can map")
		}
		return peer.m, nil
	}) {
		out.Errors = append(out.Errors, err.Error())
	}
	if mi.tableKnow {
		out.Table = m.Table
	}
	for i, col := range m.Columns {
		mc := ModelColumn{Name: col.Name, Field: col.Field, Type: col.Type, Nullable: col.Nullable, Default: col.Default, JSON: col.JSON}
		if i == m.PK {
			mc.Key = "primary"
			if col.AutoID {
				mc.Key += ", generated"
			}
		}
		mc.Role = [...]string{"", "created_at", "updated_at", "deleted_at"}[col.Role]
		out.Columns = append(out.Columns, mc)
	}
	for _, e := range m.Edges {
		r := ModelRelation{
			Name: e.Name, Field: e.Field, Model: e.TargetName,
			Kind:       [...]string{"", "belongs_to", "has_one", "has_many", "belongs_to_many"}[e.Kind],
			ForeignKey: e.ForeignKey, OwnerKey: e.OwnerKey, LocalKey: e.LocalKey, Pivot: e.Table,
		}
		if t := mi.targets[e.Target]; t != nil {
			r.Model = qualified(t)
		}
		if e.ForeignPivotKey != "" {
			r.PivotKeys = e.ForeignPivotKey + ", " + e.RelatedPivotKey
		}
		out.Relations = append(out.Relations, r)
	}
	for _, cnt := range m.Counts {
		out.Counts = append(out.Counts, ModelCount{Field: cnt.Field, Relation: cnt.Relation})
	}
	for i, h := range dbmeta.Hooks {
		if m.Hooks&(1<<i) != 0 {
			out.Hooks = append(out.Hooks, h)
		}
	}
	return out
}

// FindModel returns the models ref names: a type name such as Post, or one
// qualified by its package name or path, such as models.Post. With none, it
// returns the closest name, if any.
func FindModel(models []Model, ref string) ([]Model, string) {
	var out []Model
	for _, m := range models {
		short := m.Name[strings.LastIndexByte(m.Name, '.')+1:]
		if ref == short || ref == m.Name || ref == m.Package+"."+short {
			out = append(out, m)
		}
	}
	if len(out) > 0 {
		return out, ""
	}
	var names []string
	for _, m := range models {
		names = append(names, m.Name, m.Name[strings.LastIndexByte(m.Name, '.')+1:])
	}
	return nil, dbmeta.Suggest(ref, names)
}
