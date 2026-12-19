// Package schema writes PostgreSQL or SQLite DDL from typed table
// blueprints, for migrations:
//
//	func createPosts(ctx context.Context) error {
//		return schema.Create(ctx, "posts", func(t *schema.Blueprint) {
//			t.ID()
//			t.ForeignID("user_id").Constrained().CascadeOnDelete()
//			t.String("title")
//			t.Boolean("published").Default(false)
//			t.Timestamps()
//			t.Index("user_id", "created_at")
//		})
//	}
//
// A blueprint collects its definitions and is checked whole before any
// statement runs; every name passes the identifier rules of package db and
// is quoted. Columns are NOT NULL unless Nullable. Defaults are typed
// literals (booleans, integers, floats, plain strings) or DefaultNow; any
// other expression needs a reviewed raw db.Exec in the migration.
//
// The statements of one call run in one transaction, or in a savepoint of
// the migration's. Nothing reads the catalog: there is no introspection and
// no automatic sync.
//
// On SQLite, whose column types are only affinities, CHECK constraints keep
// what PostgreSQL's types enforce: integers in range in Integer, BigInteger
// and ForeignID columns, numbers in Float ones, the length of String columns, 0
// or 1 in Boolean ones, valid JSON in JSON ones and lower-case 8-4-4-4-12 hex
// text in UUID ones. A raw numeric column there rounds to a float: keep exact
// decimals as Text or as a BigInteger of the smallest unit. ID is an INTEGER PRIMARY KEY AUTOINCREMENT, so ids are never
// reused, and timestamps are text in UTC (DefaultNow writes the same layout
// as the driver). SQLite itself refuses what it cannot alter, such as adding
// a UNIQUE column or one with a DefaultNow default to an existing table.
//
// Such a change rebuilds the table: create the new one, copy the rows, drop
// the old one and rename the new one. On SQLite, dropping a table first deletes
// its rows, which fires ON DELETE CASCADE in the tables that reference it, so
// Drop refuses a referenced table, as PostgreSQL does. Rebuild the referencing
// tables in the same migration, and drop them first:
//
//	schema.Create(ctx, "posts_new", newPosts)
//	db.Exec(ctx, `INSERT INTO posts_new (id, title) SELECT id, title FROM posts`)
//	schema.Create(ctx, "comments_new", func(t *schema.Blueprint) {
//		t.ID()
//		t.ForeignID("post_id").References("posts_new", "id").CascadeOnDelete()
//	})
//	db.Exec(ctx, `INSERT INTO comments_new (id, post_id) SELECT id, post_id FROM comments`)
//	schema.Drop(ctx, "comments")
//	schema.Drop(ctx, "posts")
//	schema.Rename(ctx, "posts_new", "posts") // comments_new follows the name
//	schema.Rename(ctx, "comments_new", "comments")
//
// A raw DROP TABLE through db.Exec has no such check.
package schema

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"unicode/utf8"

	db "github.com/go-origo/origo/database"
	"github.com/go-origo/origo/database/internal/plan"
	"github.com/go-origo/origo/internal/dbmeta"
)

type colType uint8

const (
	tBigID colType = iota + 1 // bigint identity primary key
	tBigInt
	tInt
	tString
	tText
	tBool
	tTimestamp
	tJSON
	tFloat
	tUUID
	tBytes
)

// Action is a referential action of a foreign key.
type action uint8

const (
	noAction action = iota
	cascade
	setNull
	restrict
)

var actionSQL = [...]string{cascade: "CASCADE", setNull: "SET NULL", restrict: "RESTRICT"}

// Column is a column definition; its methods modify it and return it.
type Column struct {
	t        *Blueprint
	name     string
	typ      colType
	length   int
	nullable bool
	def      string // SQL literal, already encoded
	hasDef   bool
	unique   bool
	refTable string
	refCol   string
	onDelete action
	onUpdate action
	errs     []error
}

func (c *Column) fail(format string, args ...any) *Column {
	c.errs = append(c.errs, fmt.Errorf("column %s: "+format, append([]any{c.name}, args...)...))
	return c
}

// Nullable allows NULL.
func (c *Column) Nullable() *Column {
	c.nullable = true
	return c
}

// Unique adds a unique constraint on the column.
func (c *Column) Unique() *Column {
	c.unique = true
	return c
}

// Default sets a literal default: a bool, an integer, a float or a string
// without backslashes.
func (c *Column) Default(v any) *Column {
	if c.hasDef {
		return c.fail("default set twice")
	}
	lit, err := literal(v)
	if err != nil {
		return c.fail("%v", err)
	}
	c.def, c.hasDef = lit, true
	return c
}

// DefaultNow defaults a timestamp to the current time.
func (c *Column) DefaultNow() *Column {
	if c.typ != tTimestamp {
		return c.fail("DefaultNow needs a timestamp")
	}
	if c.hasDef {
		return c.fail("default set twice")
	}
	c.def, c.hasDef = nowSQL, true
	return c
}

// literal encodes v as a PostgreSQL literal.
func literal(v any) (string, error) {
	switch x := v.(type) {
	case bool:
		if x {
			return "TRUE", nil
		}
		return "FALSE", nil
	case int:
		return strconv.Itoa(x), nil
	case int8, int16, int32, int64:
		return fmt.Sprint(x), nil
	case uint8, uint16, uint32:
		return fmt.Sprint(x), nil
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) {
			return "", errors.New("non-finite float default")
		}
		return strconv.FormatFloat(x, 'g', -1, 64), nil
	case string:
		// Without backslashes the literal reads the same under any
		// standard_conforming_strings setting.
		if !utf8.ValidString(x) || strings.ContainsAny(x, "\\\x00") {
			return "", errors.New("string default with a backslash, NUL or invalid UTF-8")
		}
		return "'" + strings.ReplaceAll(x, "'", "''") + "'", nil
	}
	return "", fmt.Errorf("unsupported default type %T; use a reviewed db.Exec", v)
}

// References makes the column a foreign key to table(column).
func (c *Column) References(table, column string) *Column {
	if c.refTable != "" {
		return c.fail("references set twice")
	}
	c.refTable, c.refCol = table, column
	return c
}

// Constrained references the plural table of a name ending in _id:
// user_id → users(id).
func (c *Column) Constrained() *Column {
	base, ok := strings.CutSuffix(c.name, "_id")
	if !ok || base == "" {
		return c.fail("Constrained needs a name ending in _id; use References")
	}
	return c.References(dbmeta.Plural(base), "id")
}

func (c *Column) setAction(dst *action, a action, what string) *Column {
	if c.refTable == "" {
		return c.fail("%s needs References or Constrained first", what)
	}
	if *dst != noAction {
		return c.fail("%s set twice", what)
	}
	*dst = a
	return c
}

// CascadeOnDelete deletes the row when the referenced row is deleted.
func (c *Column) CascadeOnDelete() *Column { return c.setAction(&c.onDelete, cascade, "on delete") }

// NullOnDelete sets the column to NULL when the referenced row is deleted;
// the column must be Nullable.
func (c *Column) NullOnDelete() *Column { return c.setAction(&c.onDelete, setNull, "on delete") }

// RestrictOnDelete forbids deleting a referenced row.
func (c *Column) RestrictOnDelete() *Column { return c.setAction(&c.onDelete, restrict, "on delete") }

// CascadeOnUpdate updates the column when the referenced key changes.
func (c *Column) CascadeOnUpdate() *Column { return c.setAction(&c.onUpdate, cascade, "on update") }

type index struct {
	name   string
	cols   []string
	unique bool
}

type alter struct {
	kind     uint8 // dropColumn, renameColumn, dropIndex
	from, to string
}

const (
	dropColumn uint8 = iota + 1
	renameColumn
	dropIndex
)

// Blueprint collects the definitions of one table.
type Blueprint struct {
	table   string
	cols    []*Column
	indexes []index
	alters  []alter
	errs    []error
}

func (t *Blueprint) add(name string, typ colType) *Column {
	c := &Column{t: t, name: name, typ: typ}
	t.cols = append(t.cols, c)
	return c
}

// ID adds "id" bigint GENERATED BY DEFAULT AS IDENTITY PRIMARY KEY, or
// integer PRIMARY KEY AUTOINCREMENT on SQLite.
func (t *Blueprint) ID() *Column { return t.add("id", tBigID) }

// ForeignID adds a bigint column for a foreign key.
func (t *Blueprint) ForeignID(name string) *Column { return t.add(name, tBigInt) }

// BigInteger adds a bigint column.
func (t *Blueprint) BigInteger(name string) *Column { return t.add(name, tBigInt) }

// Integer adds an integer column.
func (t *Blueprint) Integer(name string) *Column { return t.add(name, tInt) }

// String adds a varchar column of length (default 255).
func (t *Blueprint) String(name string, length ...int) *Column {
	c := t.add(name, tString)
	switch len(length) {
	case 0:
		c.length = 255
	case 1:
		c.length = length[0]
		if c.length < 1 || c.length > 10485760 {
			c.fail("invalid length")
		}
	default:
		c.fail("one length at most")
	}
	return c
}

// Text adds a text column.
func (t *Blueprint) Text(name string) *Column { return t.add(name, tText) }

// Boolean adds a boolean column.
func (t *Blueprint) Boolean(name string) *Column { return t.add(name, tBool) }

// Float adds a double precision column.
func (t *Blueprint) Float(name string) *Column { return t.add(name, tFloat) }

// Timestamp adds a timestamptz column.
func (t *Blueprint) Timestamp(name string) *Column { return t.add(name, tTimestamp) }

// JSON adds a jsonb column, for db:",json" fields.
func (t *Blueprint) JSON(name string) *Column { return t.add(name, tJSON) }

// UUID adds a uuid column.
func (t *Blueprint) UUID(name string) *Column { return t.add(name, tUUID) }

// Binary adds a bytea column.
func (t *Blueprint) Binary(name string) *Column { return t.add(name, tBytes) }

// Timestamps adds created_at and updated_at, NOT NULL with a current-time
// default, matching the model's CreatedAt and UpdatedAt.
func (t *Blueprint) Timestamps() {
	t.Timestamp("created_at").DefaultNow()
	t.Timestamp("updated_at").DefaultNow()
}

// SoftDeletes adds a nullable deleted_at, for model.DeletedAt.
func (t *Blueprint) SoftDeletes() { t.Timestamp("deleted_at").Nullable() }

// Index adds an index on columns, named table_columns_index.
func (t *Blueprint) Index(columns ...string) {
	t.indexes = append(t.indexes, index{cols: columns})
}

// UniqueIndex adds a unique index on columns, named table_columns_unique.
func (t *Blueprint) UniqueIndex(columns ...string) {
	t.indexes = append(t.indexes, index{cols: columns, unique: true})
}

// DropColumn drops a column (Table only).
func (t *Blueprint) DropColumn(name string) {
	t.alters = append(t.alters, alter{kind: dropColumn, from: name})
}

// RenameColumn renames a column (Table only).
func (t *Blueprint) RenameColumn(from, to string) {
	t.alters = append(t.alters, alter{kind: renameColumn, from: from, to: to})
}

// DropIndex drops an index by name (Table only).
func (t *Blueprint) DropIndex(name string) {
	t.alters = append(t.alters, alter{kind: dropIndex, from: name})
}

func indexName(table string, idx index) string {
	if idx.name != "" {
		return idx.name
	}
	suffix := "_index"
	if idx.unique {
		suffix = "_unique"
	}
	return strings.ReplaceAll(table, ".", "_") + "_" + strings.Join(idx.cols, "_") + suffix
}

// sql writes the statements of the blueprint in dialect d; create selects
// CREATE TABLE over ALTER TABLE.
func (t *Blueprint) sql(create bool, d db.Dialect) ([]string, error) {
	errs := t.errs
	ident := func(b *strings.Builder, name string) {
		if err := plan.AppendIdent(b, name); err != nil {
			errs = append(errs, fmt.Errorf("invalid identifier %s", plan.Quote(name)))
		}
	}
	if !validTable(t.table) {
		return nil, invalid("table", t.table, "invalid table name")
	}
	if create && len(t.cols) == 0 {
		errs = append(errs, errors.New("a table needs a column"))
	}
	if create && len(t.alters) > 0 {
		errs = append(errs, errors.New("drop and rename belong to schema.Table"))
	}
	seen := map[string]bool{}
	pks := 0
	for _, c := range t.cols {
		errs = append(errs, c.errs...)
		if !dbmeta.ValidIdent(c.name) {
			errs = append(errs, fmt.Errorf("invalid column name %s", plan.Quote(c.name)))
		}
		if seen[c.name] {
			errs = append(errs, fmt.Errorf("column %s defined twice", c.name))
		}
		seen[c.name] = true
		if c.typ == tBigID {
			pks++
			if c.nullable || c.hasDef || c.refTable != "" {
				errs = append(errs, fmt.Errorf("column %s: an identity key takes no Nullable, Default or References", c.name))
			}
		}
		if c.onDelete == setNull && !c.nullable {
			errs = append(errs, fmt.Errorf("column %s: NullOnDelete needs Nullable", c.name))
		}
		if c.refTable != "" && (!validTable(c.refTable) || !dbmeta.ValidIdent(c.refCol)) {
			errs = append(errs, fmt.Errorf("column %s: invalid reference", c.name))
		}
		if !create && c.typ == tBigID {
			errs = append(errs, fmt.Errorf("column %s: ID belongs to schema.Create", c.name))
		}
	}
	if pks > 1 {
		errs = append(errs, errors.New("more than one ID"))
	}
	names := map[string]bool{}
	for _, idx := range t.indexes {
		if len(idx.cols) == 0 {
			errs = append(errs, errors.New("an index needs columns"))
			continue
		}
		for _, c := range idx.cols {
			if !dbmeta.ValidIdent(c) {
				errs = append(errs, fmt.Errorf("invalid index column %s", plan.Quote(c)))
			}
		}
		n := indexName(t.table, idx)
		if !dbmeta.ValidIdent(n) {
			errs = append(errs, fmt.Errorf("index name %s is invalid or longer than %d bytes", plan.Quote(n), dbmeta.MaxIdent))
		}
		if names[n] {
			errs = append(errs, fmt.Errorf("index %s defined twice", n))
		}
		names[n] = true
	}
	for _, a := range t.alters {
		idents := []string{a.from}
		if a.kind == renameColumn {
			idents = append(idents, a.to)
		}
		for _, n := range idents {
			if !dbmeta.ValidIdent(n) {
				errs = append(errs, fmt.Errorf("invalid name %s", plan.Quote(n)))
			}
		}
	}
	if len(errs) > 0 {
		return nil, &db.Error{Kind: db.ErrInvalidQuery, Clause: "schema", Name: t.table, Detail: errors.Join(errs...).Error()}
	}
	var out []string
	var b strings.Builder
	colDef := func(c *Column) {
		ident(&b, c.name)
		b.WriteString(" ")
		b.WriteString(typeSQL(c, d))
		if c.typ == tBigID {
			if d == db.SQLite {
				// An INTEGER PRIMARY KEY is the rowid; AUTOINCREMENT
				// never reuses the id of a deleted row, as an identity.
				b.WriteString(" PRIMARY KEY AUTOINCREMENT")
				return
			}
			b.WriteString(" GENERATED BY DEFAULT AS IDENTITY PRIMARY KEY")
			return
		}
		if !c.nullable {
			b.WriteString(" NOT NULL")
		}
		if c.hasDef {
			b.WriteString(" DEFAULT ")
			if c.def == nowSQL && d == db.SQLite {
				b.WriteString(sqliteNow)
			} else {
				b.WriteString(c.def)
			}
		}
		if d == db.SQLite {
			sqliteCheck(&b, c, ident)
		}
		if c.unique {
			b.WriteString(" UNIQUE")
		}
		if c.refTable != "" {
			b.WriteString(" REFERENCES ")
			ident(&b, c.refTable)
			b.WriteString(" (")
			ident(&b, c.refCol)
			b.WriteString(")")
			if c.onDelete != noAction {
				b.WriteString(" ON DELETE ")
				b.WriteString(actionSQL[c.onDelete])
			}
			if c.onUpdate != noAction {
				b.WriteString(" ON UPDATE ")
				b.WriteString(actionSQL[c.onUpdate])
			}
		}
	}
	if create {
		b.WriteString("CREATE TABLE ")
		ident(&b, t.table)
		b.WriteString(" (")
		for i, c := range t.cols {
			if i > 0 {
				b.WriteString(", ")
			}
			colDef(c)
		}
		b.WriteString(")")
		out = append(out, b.String())
	} else {
		for _, c := range t.cols {
			b.Reset()
			b.WriteString("ALTER TABLE ")
			ident(&b, t.table)
			b.WriteString(" ADD COLUMN ")
			colDef(c)
			out = append(out, b.String())
		}
		for _, a := range t.alters {
			b.Reset()
			switch a.kind {
			case dropColumn:
				b.WriteString("ALTER TABLE ")
				ident(&b, t.table)
				b.WriteString(" DROP COLUMN ")
				ident(&b, a.from)
			case renameColumn:
				b.WriteString("ALTER TABLE ")
				ident(&b, t.table)
				b.WriteString(" RENAME COLUMN ")
				ident(&b, a.from)
				b.WriteString(" TO ")
				ident(&b, a.to)
			case dropIndex:
				b.WriteString("DROP INDEX ")
				if schema, _, ok := strings.Cut(t.table, "."); ok {
					ident(&b, schema+"."+a.from)
				} else {
					ident(&b, a.from)
				}
			}
			out = append(out, b.String())
		}
	}
	for _, idx := range t.indexes {
		out = append(out, indexSQL(t.table, idx, false, d, ident))
	}
	if len(errs) > 0 {
		return nil, &db.Error{Kind: db.ErrInvalidQuery, Clause: "schema", Name: t.table, Detail: errors.Join(errs...).Error()}
	}
	return out, nil
}

func indexSQL(table string, idx index, concurrently bool, d db.Dialect, ident func(*strings.Builder, string)) string {
	var b strings.Builder
	b.WriteString("CREATE ")
	if idx.unique {
		b.WriteString("UNIQUE ")
	}
	b.WriteString("INDEX ")
	if concurrently {
		b.WriteString("CONCURRENTLY ")
	}
	name, on := indexName(table, idx), table
	if schema, base, ok := strings.Cut(table, "."); ok && d == db.SQLite {
		// SQLite qualifies the index, never the table it is on.
		name, on = schema+"."+name, base
	}
	ident(&b, name)
	b.WriteString(" ON ")
	ident(&b, on)
	b.WriteString(" (")
	for i, c := range idx.cols {
		if i > 0 {
			b.WriteString(", ")
		}
		ident(&b, c)
	}
	b.WriteString(")")
	return b.String()
}

func typeSQL(c *Column, d db.Dialect) string {
	if d == db.SQLite && c.typ != tString {
		return sqliteTypes[c.typ]
	}
	switch c.typ {
	case tBigID, tBigInt:
		return "bigint"
	case tInt:
		return "integer"
	case tString:
		return "varchar(" + strconv.Itoa(c.length) + ")"
	case tText:
		return "text"
	case tBool:
		return "boolean"
	case tTimestamp:
		return "timestamptz"
	case tJSON:
		return "jsonb"
	case tFloat:
		return "double precision"
	case tUUID:
		return "uuid"
	default:
		return "bytea"
	}
}

const nowSQL = "CURRENT_TIMESTAMP"

// sqliteNow is the current time, to the millisecond, in the layout the
// SQLite driver writes (2006-01-02 15:04:05.999999999-07:00): trailing zeros
// of the fraction, and a bare '.', are dropped. The same instant must be the
// same text, or a value read back and bound again matches nothing and a
// cursor over the column never advances.
const sqliteNow = "(rtrim(rtrim(strftime('%Y-%m-%d %H:%M:%f', 'now'), '0'), '.') || '+00:00')"

// sqliteTypes names the declared types of SQLite columns but varchar's.
// "timestamp" is the one the driver reads back as time.Time.
var sqliteTypes = [...]string{
	tBigID: "integer", tBigInt: "bigint", tInt: "integer",
	tText: "text", tBool: "boolean", tTimestamp: "timestamp", tJSON: "text",
	tFloat: "real", tUUID: "text", tBytes: "blob",
}

// uuidGlob matches a UUID in PostgreSQL's output form.
var uuidGlob = func() string {
	var b strings.Builder
	for i, n := range []int{8, 4, 4, 4, 12} {
		if i > 0 {
			b.WriteByte('-')
		}
		b.WriteString(strings.Repeat("[0-9a-f]", n))
	}
	return b.String()
}()

// sqliteCheck adds the CHECK constraint that enforces on SQLite what the
// PostgreSQL type of c does.
func sqliteCheck(b *strings.Builder, c *Column, ident func(*strings.Builder, string)) {
	switch c.typ {
	case tString:
		b.WriteString(" CHECK (length(")
		ident(b, c.name)
		b.WriteString(") <= ")
		b.WriteString(strconv.Itoa(c.length))
		b.WriteString(")")
	case tBigInt, tInt, tFloat:
		// A column's affinity converts '5' to 5 before the check, and keeps
		// what it cannot convert.
		typ := "integer"
		if c.typ == tFloat {
			typ = "real"
		}
		b.WriteString(" CHECK (typeof(")
		ident(b, c.name)
		b.WriteString(") IN ('" + typ + "', 'null')")
		if c.typ == tInt {
			b.WriteString(" AND ")
			ident(b, c.name)
			b.WriteString(" BETWEEN -2147483648 AND 2147483647")
		}
		b.WriteString(")")
	case tBool:
		b.WriteString(" CHECK (")
		ident(b, c.name)
		b.WriteString(" IN (0, 1))")
	case tJSON:
		b.WriteString(" CHECK (json_valid(")
		ident(b, c.name)
		b.WriteString("))")
	case tUUID:
		b.WriteString(" CHECK (")
		ident(b, c.name)
		b.WriteString(" GLOB '")
		b.WriteString(uuidGlob)
		b.WriteString("')")
	}
}

func validTable(s string) bool {
	schema, table, ok := strings.Cut(s, ".")
	if !ok {
		return dbmeta.ValidIdent(s)
	}
	return dbmeta.ValidIdent(schema) && dbmeta.ValidIdent(table)
}

func invalid(clause, name, detail string) error {
	return &db.Error{Kind: db.ErrInvalidQuery, Clause: clause, Name: name, Detail: detail}
}

// SQL returns the PostgreSQL statements Create would run, for review and
// tests.
func SQL(table string, define func(*Blueprint)) ([]string, error) {
	return build(table, define, true, db.Postgres)
}

// AlterSQL returns the PostgreSQL statements Table would run.
func AlterSQL(table string, define func(*Blueprint)) ([]string, error) {
	return build(table, define, false, db.Postgres)
}

// SQLFor returns the statements Create would run on a database of dialect d.
func SQLFor(d db.Dialect, table string, define func(*Blueprint)) ([]string, error) {
	return build(table, define, true, d)
}

// AlterSQLFor returns the statements Table would run on a database of
// dialect d.
func AlterSQLFor(d db.Dialect, table string, define func(*Blueprint)) ([]string, error) {
	return build(table, define, false, d)
}

func build(table string, define func(*Blueprint), create bool, d db.Dialect) ([]string, error) {
	if define == nil {
		return nil, invalid("schema", table, "nil definition")
	}
	if !d.Known() {
		return nil, &db.Error{Kind: db.ErrUnsupported, Clause: "schema", Name: table, Detail: "unknown dialect"}
	}
	t := &Blueprint{table: table}
	define(t)
	return t.sql(create, d)
}

// run executes stmts in one transaction, a savepoint inside one.
func run(ctx context.Context, stmts []string) error {
	return db.Transaction(ctx, func(ctx context.Context) error {
		for _, s := range stmts {
			if _, err := db.Exec(ctx, s); err != nil {
				return err
			}
		}
		return nil
	})
}

// Create creates table from the blueprint, with its indexes.
func Create(ctx context.Context, table string, define func(*Blueprint)) error {
	stmts, err := SQLFor(plan.DialectOf(ctx), table, define)
	if err != nil {
		return err
	}
	return run(ctx, stmts)
}

// Table alters table: it adds the blueprint's columns and indexes and runs
// its drops and renames, in declaration order per kind.
func Table(ctx context.Context, table string, define func(*Blueprint)) error {
	stmts, err := AlterSQLFor(plan.DialectOf(ctx), table, define)
	if err != nil {
		return err
	}
	return run(ctx, stmts)
}

func one(ctx context.Context, verb, table, tail string) error {
	if !validTable(table) {
		return invalid("schema", table, "invalid table name")
	}
	var b strings.Builder
	b.WriteString(verb)
	_ = plan.AppendIdent(&b, table)
	b.WriteString(tail)
	_, err := db.Exec(ctx, b.String())
	return err
}

// Drop drops table. It fails when another table references it: PostgreSQL
// refuses that itself, while SQLite would delete or orphan the rows there.
func Drop(ctx context.Context, table string) error { return drop(ctx, "DROP TABLE ", table) }

// DropIfExists drops table when it exists, as Drop does.
func DropIfExists(ctx context.Context, table string) error {
	return drop(ctx, "DROP TABLE IF EXISTS ", table)
}

func drop(ctx context.Context, verb, table string) error {
	if plan.DialectOf(ctx) != db.SQLite || !validTable(table) {
		return one(ctx, verb, table, "")
	}
	// One transaction, which holds the write lock: no table can start to
	// reference this one between the check and the drop.
	return db.Transaction(ctx, func(ctx context.Context) error {
		name := table[strings.LastIndexByte(table, '.')+1:]
		var refs []string
		if err := db.Select(ctx, &refs, `SELECT DISTINCT m.name FROM sqlite_schema AS m, pragma_foreign_key_list(m.name) AS f
			WHERE m.type = 'table' AND lower(f."table") = lower($1) AND lower(m.name) <> lower($1) ORDER BY m.name`, name); err != nil {
			return err
		}
		if len(refs) > 0 {
			return &db.Error{Kind: db.ErrUnsupported, Clause: "schema", Name: table, Detail: "referenced by " + strings.Join(refs, ", ") + ", whose rows SQLite would delete or orphan; drop the referencing tables first (package schema shows a table rebuild)"}
		}
		return one(ctx, verb, table, "")
	})
}

// Rename renames table to name, an unqualified table name.
func Rename(ctx context.Context, table, name string) error {
	if !dbmeta.ValidIdent(name) {
		return invalid("schema", name, "invalid table name")
	}
	var tail strings.Builder
	tail.WriteString(" RENAME TO ")
	_ = plan.AppendIdent(&tail, name)
	return one(ctx, "ALTER TABLE ", table, tail.String())
}

// CreateIndexConcurrently builds an index without blocking writes. It
// cannot run in a transaction: call it from a migration with
// NoTransaction, and make the migration safe to rerun, since a failure
// leaves an invalid index behind. SQLite has no such build and fails with
// db.ErrUnsupported: use Index in a transactional migration there.
func CreateIndexConcurrently(ctx context.Context, table string, unique bool, columns ...string) error {
	t := &Blueprint{table: table, cols: nil}
	t.indexes = []index{{cols: columns, unique: unique}}
	// Validate through the alter path, which checks indexes and names.
	if _, err := t.sql(false, db.Postgres); err != nil {
		return err
	}
	if plan.DialectOf(ctx) == db.SQLite {
		return &db.Error{Kind: db.ErrUnsupported, Clause: "schema", Name: table, Detail: "SQLite cannot build an index without blocking writes; use Index in a transactional migration"}
	}
	if inTx(ctx) {
		return &db.Error{Kind: db.ErrUnsupported, Clause: "schema", Name: table, Detail: "CREATE INDEX CONCURRENTLY cannot run in a transaction; use a NoTransaction migration"}
	}
	stmt := indexSQL(table, t.indexes[0], true, db.Postgres, func(b *strings.Builder, n string) { _ = plan.AppendIdent(b, n) })
	_, err := db.Exec(ctx, stmt)
	return err
}

// inTx reports whether ctx carries a transaction.
func inTx(ctx context.Context) bool {
	s, err := plan.Acquire(ctx)
	if err != nil {
		return false
	}
	defer s.Release()
	return s.InTx
}
