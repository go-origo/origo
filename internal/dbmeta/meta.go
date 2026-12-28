package dbmeta

import (
	"fmt"
	"slices"
	"strings"
)

// Kind classifies a field type for mapping.
type Kind uint8

const (
	// Scalar binds and scans as one column: numbers, strings, bools, []byte,
	// time.Time, sql.Scanner and driver.Valuer types, and pointers to them.
	Scalar Kind = iota + 1
	// StructValue is any other struct value.
	StructValue
	// StructPtr is a pointer to such a struct.
	StructPtr
	// StructSlice is a slice of such structs.
	StructSlice
	// Other is anything else: maps, other slices, interfaces, funcs, channels.
	Other
)

// Field is one struct field as an adapter sees it.
type Field struct {
	Name      string
	Index     int
	Exported  bool
	Anonymous bool
	DB        string
	HasDB     bool
	Model     string
	HasModel  bool
	Kind      Kind
	// Type names the scalar type after removing one pointer, such as "int64"
	// or "time.Time", for comparing keys.
	Type      string
	Nullable  bool // a pointer to a scalar
	Time      bool // time.Time or *time.Time
	SignedInt bool // int, int8, int16, int32 or int64
	// SoftDelete is set for the model.DeletedAt type.
	SoftDelete bool
	// Encrypted is set for hash.Encrypted.
	Encrypted bool
	// Elem is the struct of a StructValue field.
	Elem *Struct
	// Target identifies the struct of a StructPtr or StructSlice field.
	Target, TargetName string
}

// Struct is a struct type as an adapter sees it.
type Struct struct {
	Name string // the Go type name, empty for an anonymous struct
	Key  string // a unique identity, such as package path + "." + Name
	// Table is TableName's result, when HasTable.
	Table    string
	HasTable bool
	Fields   []Field
	// Methods are the reserved hook methods of the pointer type, by name,
	// with whether their signature is func(context.Context) error.
	Methods map[string]bool
}

// Hooks are the reserved model hook method names, in Hook bit order.
var Hooks = [...]string{"BeforeCreate", "AfterCreate", "BeforeUpdate", "AfterUpdate", "BeforeDelete", "AfterDelete"}

// Hook is a bit set of the hooks a model declares.
type Hook uint8

// Hook bits, in the order of Hooks.
const (
	BeforeCreate Hook = 1 << iota
	AfterCreate
	BeforeUpdate
	AfterUpdate
	BeforeDelete
	AfterDelete
)

// Role is a column the model maintains itself.
type Role uint8

const (
	RoleNone Role = iota
	RoleCreatedAt
	RoleUpdatedAt
	RoleDeletedAt
)

// Column is one mapped column.
type Column struct {
	Name     string
	Field    string // Go field path, such as Meta.Title
	Path     []int  // struct index path
	Type     string
	PK       bool
	AutoID   bool // a signed integer key the database generates when zero
	Default  bool // omitted from inserts when zero
	JSON     bool
	Nullable bool
	// Encrypted is set for a hash.Encrypted column.
	Encrypted bool
	// SignedInt is set for a signed integer kind, named types such as
	// type UserID int64 included.
	SignedInt bool
	Role      Role
}

// EdgeKind is a relationship kind.
type EdgeKind uint8

const (
	BelongsTo EdgeKind = iota + 1
	HasOne
	HasMany
	BelongsToMany
)

var edgeKinds = map[string]EdgeKind{"belongs_to": BelongsTo, "has_one": HasOne, "has_many": HasMany, "belongs_to_many": BelongsToMany}

// Edge is one relationship field. Keys left empty in the tag are filled by
// BindEdges.
type Edge struct {
	Name       string // snake_case of the field
	Field      string
	Path       []int
	Kind       EdgeKind
	Target     string
	TargetName string
	ForeignKey string
	OwnerKey   string
	LocalKey   string
	// Pivot table and keys of BelongsToMany.
	Table, ForeignPivotKey, RelatedPivotKey string
}

// Count is a read-only field filled by WithCount: model:"count=relation".
type Count struct {
	Field    string
	Path     []int
	Relation string
}

// Model is the descriptor of a mapped struct.
type Model struct {
	Name       string
	Key        string
	Table      string
	Columns    []Column
	PK         int // index in Columns, or -1
	SoftDelete int // index of the model.DeletedAt column, or -1
	Edges      []Edge
	Counts     []Count
	Hooks      Hook
	index      map[string]int
	names      []string
}

// Edge returns the relationship called name.
func (m *Model) Edge(name string) (*Edge, bool) {
	for i := range m.Edges {
		if m.Edges[i].Name == name {
			return &m.Edges[i], true
		}
	}
	return nil, false
}

// Count returns the count field of relation.
func (m *Model) Count(relation string) (*Count, bool) {
	for i := range m.Counts {
		if m.Counts[i].Relation == relation {
			return &m.Counts[i], true
		}
	}
	return nil, false
}

// EdgeNames returns the relationship names, for suggestions.
func (m *Model) EdgeNames() []string {
	out := make([]string, len(m.Edges))
	for i, e := range m.Edges {
		out[i] = e.Name
	}
	return out
}

// Lookup returns the index of column name.
func (m *Model) Lookup(name string) (int, bool) {
	i, ok := m.index[name]
	return i, ok
}

// Names returns the column names in descriptor order. Do not modify it.
func (m *Model) Names() []string { return m.names }

// Error is a mapping error on one field.
type Error struct {
	Type  string // Go type name
	Field string // field path, empty for the type itself
	Msg   string
}

func (e *Error) Error() string {
	name := e.Type
	if name == "" {
		name = "struct"
	}
	if e.Field != "" {
		name += "." + e.Field
	}
	return name + ": " + e.Msg
}

type compiler struct {
	s    *Struct
	m    *Model
	errs []error
	pks  int
}

func (c *compiler) fail(field, format string, args ...any) {
	c.errs = append(c.errs, &Error{Type: c.s.Name, Field: field, Msg: fmt.Sprintf(format, args...)})
}

// Compile maps the scalar columns and relationship fields of s. The result
// is usable as a destination of raw queries even when CheckModel fails.
func Compile(s *Struct) (*Model, []error) {
	c := &compiler{s: s, m: &Model{Name: s.Name, Key: s.Key, PK: -1, SoftDelete: -1, index: map[string]int{}}}
	c.fields(s, nil, "", true)
	for _, cnt := range c.m.Counts {
		if _, ok := c.m.Edge(cnt.Relation); !ok {
			c.fail(cnt.Field, "count=%s names no relationship of %s", truncate(cnt.Relation), s.Name)
		}
	}
	for i, h := range Hooks {
		ok, has := s.Methods[h]
		switch {
		case !has:
		case !ok:
			c.fail(h, "a %s hook must be func(context.Context) error on the pointer receiver", h)
		default:
			c.m.Hooks |= 1 << i
		}
	}
	if c.pks == 0 {
		for i, col := range c.m.Columns {
			if col.Field == "ID" {
				c.m.Columns[i].PK = true
				c.m.PK = i
			}
		}
	}
	if c.m.PK >= 0 {
		col := &c.m.Columns[c.m.PK]
		if col.JSON {
			c.fail(col.Field, "a primary key cannot be a json column")
		}
		if col.Nullable {
			c.fail(col.Field, "a primary key cannot be nullable")
		}
		col.AutoID = col.SignedIntKey()
	}
	switch {
	case s.HasTable:
		c.m.Table = s.Table
		if !validTable(s.Table) {
			c.fail("", "TableName() returns an invalid table name")
		}
	case s.Name != "":
		c.m.Table = TableName(s.Name)
	}
	c.m.names = make([]string, len(c.m.Columns))
	for i, col := range c.m.Columns {
		c.m.names[i] = col.Name
	}
	return c.m, c.errs
}

// SignedIntKey reports whether the column is a non-null signed integer, by
// kind, so a named key type such as type UserID int64 counts.
func (col Column) SignedIntKey() bool { return !col.Nullable && col.SignedInt }

func validTable(s string) bool {
	schema, table, ok := strings.Cut(s, ".")
	if !ok {
		return ValidIdent(s)
	}
	return ValidIdent(schema) && ValidIdent(table)
}

func (c *compiler) fields(s *Struct, prefix []int, fieldPrefix string, top bool) {
	for _, f := range s.Fields {
		path := append(slices.Clip(prefix), f.Index)
		name := fieldPrefix + f.Name
		if !f.Exported {
			if f.HasDB || f.HasModel {
				c.fail(name, "an unexported field cannot be mapped")
			}
			continue
		}
		if f.HasDB && f.DB == "-" {
			if f.HasModel {
				c.fail(name, `db:"-" conflicts with the model tag`)
			}
			continue
		}
		if f.HasModel {
			if f.HasDB {
				c.fail(name, "a field takes a db tag or a model tag, not both")
				continue
			}
			if !top {
				c.fail(name, "relationships cannot be declared in an embedded struct")
				continue
			}
			c.edge(f, path)
			continue
		}
		col, opts, ok := c.dbTag(name, f)
		if !ok {
			continue
		}
		if opts["embed"] {
			if f.Kind != StructValue || f.Elem == nil {
				c.fail(name, `db:",embed" needs a struct value`)
				continue
			}
			c.fields(f.Elem, path, name+".", false)
			continue
		}
		switch {
		case opts["json"]:
		case f.Kind == Scalar:
		case f.Anonymous && f.Kind == StructValue:
			c.fail(name, `an embedded struct needs db:",embed", db:",json" or db:"-"`)
			continue
		case f.Kind == StructPtr || f.Kind == StructSlice:
			c.fail(name, `a struct pointer or slice needs a model relationship tag, db:",json" or db:"-"`)
			continue
		default:
			c.fail(name, `unsupported field type; use db:",json" or db:"-"`)
			continue
		}
		if col == "" {
			col = Snake(f.Name)
		}
		if f.Encrypted && opts["json"] {
			c.fail(name, "an encrypted column is never a json column: remove the json option")
			continue
		}
		column := Column{Name: col, Field: name, Path: path, Type: f.Type, Default: opts["default"], JSON: opts["json"], Nullable: f.Nullable, Encrypted: f.Encrypted, SignedInt: f.SignedInt}
		if f.SoftDelete {
			switch {
			case !top || opts["json"] || opts["pk"]:
				c.fail(name, "model.DeletedAt must be a plain top-level column")
				continue
			case c.m.SoftDelete >= 0:
				c.fail(name, "more than one model.DeletedAt column")
				continue
			}
			column.Role = RoleDeletedAt
			c.m.SoftDelete = len(c.m.Columns)
		}
		if top {
			switch f.Name {
			case "CreatedAt", "UpdatedAt":
				if !f.Time || opts["json"] {
					c.fail(name, "%s must be a time.Time or *time.Time column", f.Name)
				} else if f.Name == "CreatedAt" {
					column.Role = RoleCreatedAt
				} else {
					column.Role = RoleUpdatedAt
				}
			}
		}
		if _, dup := c.m.index[col]; dup {
			c.fail(name, "duplicate column %q", col)
			continue
		}
		if opts["pk"] {
			c.pks++
			if c.pks > 1 {
				c.fail(name, `more than one db:",pk" field; composite keys are not supported`)
			} else {
				column.PK = true
				c.m.PK = len(c.m.Columns)
			}
		}
		c.m.index[col] = len(c.m.Columns)
		c.m.Columns = append(c.m.Columns, column)
	}
}

// dbTag parses `db:"name,option,..."`.
func (c *compiler) dbTag(field string, f Field) (string, map[string]bool, bool) {
	opts := map[string]bool{}
	if !f.HasDB {
		return "", opts, true
	}
	name, rest, _ := strings.Cut(f.DB, ",")
	if name != "" && !ValidIdent(name) {
		c.fail(field, "invalid column name in db tag")
		return "", nil, false
	}
	if rest != "" {
		for o := range strings.SplitSeq(rest, ",") {
			switch o {
			case "pk", "default", "json", "embed":
			default:
				c.fail(field, "unknown db tag option %q", truncate(o))
				return "", nil, false
			}
			if opts[o] {
				c.fail(field, "repeated db tag option %q", o)
				return "", nil, false
			}
			opts[o] = true
		}
	}
	switch {
	case opts["embed"] && (name != "" || len(opts) > 1):
		c.fail(field, `db:",embed" takes no name or other option`)
		return "", nil, false
	case opts["pk"] && opts["json"]:
		c.fail(field, "a primary key cannot be a json column")
		return "", nil, false
	}
	return name, opts, true
}

var edgeOptions = map[EdgeKind][]string{
	BelongsTo:     {"foreign_key", "owner_key"},
	HasOne:        {"foreign_key", "local_key"},
	HasMany:       {"foreign_key", "local_key"},
	BelongsToMany: {"table", "foreign_pivot_key", "related_pivot_key"},
}

func (c *compiler) edge(f Field, path []int) {
	kindName, rest, _ := strings.Cut(f.Model, ",")
	if rel, ok := strings.CutPrefix(kindName, "count="); ok {
		switch {
		case rest != "":
			c.fail(f.Name, "count takes no other option")
		case !ValidIdent(rel):
			c.fail(f.Name, "invalid relationship in count")
		case f.Kind != Scalar || f.Nullable || !f.SignedInt:
			c.fail(f.Name, "a count field must be a signed integer")
		default:
			c.m.Counts = append(c.m.Counts, Count{Field: f.Name, Path: path, Relation: rel})
		}
		return
	}
	kind, ok := edgeKinds[kindName]
	if !ok {
		c.fail(f.Name, "unknown model tag %q", truncate(kindName))
		return
	}
	want := StructPtr
	if kind == HasMany || kind == BelongsToMany {
		want = StructSlice
	}
	if f.Kind != want {
		if want == StructPtr {
			c.fail(f.Name, "%s needs a pointer to a struct", kindName)
		} else {
			c.fail(f.Name, "%s needs a slice of structs", kindName)
		}
		return
	}
	e := Edge{Name: Snake(f.Name), Field: f.Name, Path: path, Kind: kind, Target: f.Target, TargetName: f.TargetName}
	if rest != "" {
		seen := map[string]bool{}
		for o := range strings.SplitSeq(rest, ",") {
			k, v, _ := strings.Cut(o, "=")
			if !slices.Contains(edgeOptions[kind], k) {
				c.fail(f.Name, "option %q does not apply to %s", truncate(k), kindName)
				return
			}
			if seen[k] {
				c.fail(f.Name, "repeated model tag option %q", k)
				return
			}
			seen[k] = true
			valid := ValidIdent(v)
			if k == "table" {
				valid = validTable(v)
			}
			if !valid {
				c.fail(f.Name, "invalid %s in model tag", k)
				return
			}
			switch k {
			case "foreign_key":
				e.ForeignKey = v
			case "owner_key":
				e.OwnerKey = v
			case "local_key":
				e.LocalKey = v
			case "table":
				e.Table = v
			case "foreign_pivot_key":
				e.ForeignPivotKey = v
			case "related_pivot_key":
				e.RelatedPivotKey = v
			}
		}
	}
	c.m.Edges = append(c.m.Edges, e)
}

// CheckModel reports what a model needs beyond a raw destination: a named
// type, a table and one primary key.
func (m *Model) CheckModel() []error {
	var errs []error
	if m.Name == "" {
		errs = append(errs, &Error{Msg: "a model must be a named struct type"})
	}
	if m.PK < 0 {
		errs = append(errs, &Error{Type: m.Name, Msg: `a model needs an ID field or one db:",pk" field`})
	}
	return errs
}

// BindEdges fills the default keys of m's relationships and checks them
// against the related models, which peer returns by Struct.Key. It never
// compiles more than the direct peers, so cyclic graphs terminate.
func (m *Model) BindEdges(peer func(key string) (*Model, error)) []error {
	var errs []error
	fail := func(e *Edge, format string, args ...any) {
		errs = append(errs, &Error{Type: m.Name, Field: e.Field, Msg: fmt.Sprintf(format, args...)})
	}
	for i := range m.Edges {
		e := &m.Edges[i]
		t, err := peer(e.Target)
		if err != nil {
			fail(e, "related model %s is invalid: %v", e.TargetName, err)
			continue
		}
		self := e.Target == m.Key
		switch e.Kind {
		case BelongsTo:
			if self && e.ForeignKey == "" {
				fail(e, "a self relationship needs an explicit foreign_key")
				continue
			}
			if e.ForeignKey == "" {
				e.ForeignKey = Snake(e.Field) + "_id"
			}
			if e.OwnerKey == "" && t.PK >= 0 {
				e.OwnerKey = t.Columns[t.PK].Name
			}
			if self && e.ForeignKey == e.OwnerKey {
				fail(e, "a self relationship needs a foreign_key other than its owner key")
				continue
			}
			checkKeys(fail, e, m, e.ForeignKey, t, e.OwnerKey)
		case HasOne, HasMany:
			if self && e.ForeignKey == "" {
				fail(e, "a self relationship needs an explicit foreign_key")
				continue
			}
			if e.ForeignKey == "" {
				e.ForeignKey = Snake(m.Name) + "_id"
			}
			if e.LocalKey == "" && m.PK >= 0 {
				e.LocalKey = m.Columns[m.PK].Name
			}
			if self && e.ForeignKey == e.LocalKey {
				fail(e, "a self relationship needs a foreign_key other than its local key")
				continue
			}
			checkKeys(fail, e, t, e.ForeignKey, m, e.LocalKey)
		case BelongsToMany:
			if self && (e.ForeignPivotKey == "" || e.RelatedPivotKey == "" || e.ForeignPivotKey == e.RelatedPivotKey) {
				fail(e, "a self relationship needs distinct explicit foreign_pivot_key and related_pivot_key")
				continue
			}
			a, b := Snake(m.Name), Snake(t.Name)
			if e.Table == "" {
				pair := []string{a, b}
				slices.Sort(pair)
				e.Table = pair[0] + "_" + pair[1]
			}
			if e.ForeignPivotKey == "" {
				e.ForeignPivotKey = a + "_id"
			}
			if e.RelatedPivotKey == "" {
				e.RelatedPivotKey = b + "_id"
			}
			if e.ForeignPivotKey == e.RelatedPivotKey {
				fail(e, "foreign_pivot_key and related_pivot_key are both %q; set distinct ones", e.ForeignPivotKey)
				continue
			}
			if m.PK < 0 || t.PK < 0 {
				fail(e, "belongs_to_many needs primary keys on both models")
			}
		}
	}
	return errs
}

// checkKeys checks that fk is a column of from and key a column of to, of
// the same type.
func checkKeys(fail func(*Edge, string, ...any), e *Edge, from *Model, fk string, to *Model, key string) {
	fi, ok := from.Lookup(fk)
	if !ok {
		fail(e, "%s has no column %q for the relationship; add it or set foreign_key", from.Name, fk)
		return
	}
	ki, ok := to.Lookup(key)
	if !ok {
		fail(e, "%s has no key column %q for the relationship", to.Name, key)
		return
	}
	if from.Columns[fi].Type != to.Columns[ki].Type {
		fail(e, "%s.%s (%s) and %s.%s (%s) have different types", from.Name, fk, from.Columns[fi].Type, to.Name, key, to.Columns[ki].Type)
	}
}

func truncate(s string) string {
	if len(s) > 32 {
		return s[:32] + "..."
	}
	return s
}
