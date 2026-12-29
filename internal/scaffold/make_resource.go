package scaffold

import (
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"
)

// ResourceParts are the values of make:resource --with.
var ResourceParts = []string{"model", "migration", "factory"}

// ResourceChannels are the values of make:resource --channels.
var ResourceChannels = []string{"http", "cli", "mcp", "ws"}

// MakeResource describes the CRUD commands origo make:resource generates.
type MakeResource struct {
	Name string // the model, an exported Go type such as Post
	// With lists the parts to generate besides the commands, some of
	// ResourceParts. Nil means all of them; without "model", the model must
	// exist in models.
	With []string
	// Channels lists the channels the printed registration binds, some of
	// ResourceChannels. None prints Call-only registrations.
	Channels []string
	// Shared leaves out the owner that a record gets in an app with auth, where each
	// command sees only the records of the logged-in user.
	Shared bool
	Now    time.Time
}

// field is a column of a model the generators write or read.
type field struct {
	Name   string // Go field
	Type   string // Go type, such as string or *time.Time
	Column string
	// Validate is the validate tag of its create input, if any.
	Validate string
	// Blueprint is its column in a create migration, such as String("title").
	Blueprint string
	// Fake is its value in a factory, such as f.Sentence(4), or empty when the test sets it.
	Fake string
}

// Nullable reports whether the field is a pointer.
func (f field) Nullable() bool { return strings.HasPrefix(f.Type, "*") }

// Elem is the type without its pointer.
func (f field) Elem() string { return strings.TrimPrefix(f.Type, "*") }

// Sample is a value of its type for the generated test, and Other a
// different one; a pointer's sample is nil.
func (f field) Sample() string { return samples[f.Type][0] }

// Other is a value other than Sample.
func (f field) Other() string { return samples[f.Type][1] }

var samples = map[string][2]string{
	"string": {`"Example"`, `"Changed"`}, "bool": {"true", "false"},
	"int": {"1", "2"}, "int32": {"1", "2"}, "int64": {"1", "2"}, "float64": {"1.5", "2.5"},
	"time.Time": {"time.Unix(1700000000, 0).UTC()", "time.Unix(1800000000, 0).UTC()"},
}

func init() {
	for t := range samples {
		samples["*"+t] = [2]string{"nil", "nil"}
	}
}

// JSON is its name in inputs and outputs.
func (f field) JSON() string { return f.Column }

var titleField = field{Name: "Title", Type: "string", Column: "title", Validate: "required,max=255", Blueprint: `String("title")`, Fake: "f.Sentence(4)"}

// ownerField names the user a record belongs to. No input has it.
var ownerField = field{Name: "UserID", Type: "int64", Column: "user_id", Blueprint: "ForeignID(\"user_id\").Constrained().CascadeOnDelete()\n\t\tt.Index(\"user_id\")"}

// resource is the data of the resource templates.
type resource struct {
	Package, Import                  string
	Model, ModelPackage, ModelImport string
	ModelAlias                       bool
	Singular, Plural                 string
	// A is the article before Singular in comments and summaries: a or an.
	A                          string
	Fields                     []field
	CreatedAt, UpdatedAt, Time bool
	Module                     string
	// Check is the field the test changes with Update, if one is not a pointer.
	Check *field
	// TestTime is set when the test's samples use package time.
	TestTime bool
	// Owner is the column of the user a record belongs to, or empty when users share them.
	Owner string
	// SQLite is set in an app with the SQLite driver, whose test needs no DATABASE_URL.
	SQLite bool
}

// NewResource plans a model, its migration and factory as With asks, and a
// package of CRUD commands for it with a test against the database, then
// prints their registration for the selected channels.
func NewResource(m Module, mr MakeResource) (*Plan, error) {
	if !token.IsIdentifier(mr.Name) || !token.IsExported(mr.Name) {
		return nil, fmt.Errorf("%q: a resource is named after its model, an exported Go type such as Post", mr.Name)
	}
	with := mr.With
	if with == nil {
		with = ResourceParts
	}
	for _, w := range with {
		if !slices.Contains(ResourceParts, w) {
			return nil, fmt.Errorf("--with: unknown %q, want some of %s", w, strings.Join(ResourceParts, ","))
		}
	}
	for _, ch := range mr.Channels {
		if !slices.Contains(ResourceChannels, ch) {
			return nil, fmt.Errorf("--channels: unknown %q, want some of %s", ch, strings.Join(ResourceChannels, ","))
		}
	}
	for _, need := range []struct{ dir, decl, what string }{
		{"bootstrap", "Options", "bootstrap.Options"},
		{"app", "App", "app.App"},
		{"database/migrations", "All", "migrations.All"},
	} {
		pkg, declared, err := readPackage(filepath.Join(m.Root, filepath.FromSlash(need.dir)))
		if err != nil {
			return nil, err
		}
		if pkg == "" || !declared[need.decl] {
			return nil, fmt.Errorf("%s/ has no %s: make:resource works in an app that origo new --with=db or --with=sqlite created", need.dir, need.what)
		}
	}

	r := resource{
		Model: mr.Name, ModelPackage: "models", ModelImport: m.Path + "/models", Module: m.Path,
		Singular: Snake(mr.Name), Plural: Table(mr.Name),
	}
	r.A = article(r.Singular)
	r.Package = strings.ReplaceAll(r.Plural, "_", "")
	r.Import = m.Path + "/" + r.Package
	if pkg, _, err := readPackage(filepath.Join(m.Root, r.Package)); err != nil {
		return nil, err
	} else if pkg != "" {
		return nil, fmt.Errorf("%s/ already holds package %s: the commands of a resource get a package of their own", r.Package, pkg)
	}

	postgres := false
	if mod, err := os.ReadFile(filepath.Join(m.Root, "go.mod")); err == nil {
		r.SQLite, postgres = requires(mod, origoPath+"/database/sqlite"), requires(mod, origoPath+"/database/postgres")
	}
	missing, err := needsTests(m.Root)
	if err != nil {
		return nil, err
	}

	owned := !mr.Shared && hasAuth(m.Root)
	if owned {
		if _, _, _, err := readModel(filepath.Join(m.Root, "models"), "User"); err != nil {
			return nil, errors.New("a record belongs to a models.User, which this app does not have: --shared writes commands for records that every logged-in user reads and changes")
		}
	}

	p := &Plan{}
	var next strings.Builder
	if slices.Contains(with, "model") {
		r.Fields, r.CreatedAt, r.UpdatedAt = []field{titleField}, true, true
		columns := r.Fields
		if owned {
			r.Owner, columns = ownerField.Column, []field{ownerField, titleField}
		}
		mp, err := NewModel(m, MakeModel{
			Name: mr.Name, Migration: slices.Contains(with, "migration"), Factory: slices.Contains(with, "factory"),
			Now: mr.Now, fields: columns,
		})
		if err != nil {
			return nil, err
		}
		p.Files = append(p.Files, mp.Files...)
		p.Registrations = append(p.Registrations, mp.Registrations...)
		next.WriteString(mp.Next + "\n")
	} else {
		pkg, fields, stamps, err := readModel(filepath.Join(m.Root, "models"), mr.Name)
		if err != nil {
			return nil, err
		}
		r.ModelPackage, r.ModelAlias = pkg, pkg != "models"
		r.Fields, r.CreatedAt, r.UpdatedAt = fields, stamps["CreatedAt"], stamps["UpdatedAt"]
		if owned {
			i := slices.IndexFunc(r.Fields, func(f field) bool { return f.Name == ownerField.Name && f.Type == ownerField.Type })
			if i < 0 {
				return nil, fmt.Errorf("models.%s has no field UserID int64, the user a record belongs to: add it with its column, or pass --shared for records that every logged-in user reads and changes", mr.Name)
			}
			r.Owner = r.Fields[i].Column
			r.Fields = slices.Delete(r.Fields, i, i+1)
		}
		for _, part := range with {
			var err error
			var sub *Plan
			switch part {
			case "migration":
				sub, err = NewMigration(m, MakeMigration{Name: "create_" + r.Plural + "_table", Now: mr.Now})
			case "factory":
				err = errors.New("--with=factory needs model: write the factory of an existing model with make:model's template, or add it by hand")
			}
			if err != nil {
				return nil, err
			}
			if sub != nil {
				p.Files = append(p.Files, sub.Files...)
				p.Registrations = append(p.Registrations, sub.Registrations...)
				next.WriteString(sub.Next + "\n")
			}
		}
	}
	if len(r.Fields) == 0 {
		return nil, fmt.Errorf("models.%s has no column the commands can write besides ID and the timestamps", mr.Name)
	}
	for i, f := range r.Fields {
		if !f.Nullable() {
			r.Check = &r.Fields[i]
			break
		}
	}
	for _, f := range r.Fields {
		r.TestTime = r.TestTime || f.Type == "time.Time"
	}
	r.Time = r.CreatedAt || r.UpdatedAt || slices.ContainsFunc(r.Fields, func(f field) bool { return strings.Contains(f.Type, "time.") })

	for _, f := range []struct{ name, tmpl string }{
		{r.Package + "/" + r.Package + ".go", "resource/resource.go.tmpl"},
		{r.Package + "/" + r.Package + "_test.go", "resource/resource_test.go.tmpl"},
	} {
		body, err := render(f.tmpl, r)
		if err != nil {
			return nil, err
		}
		if err := p.Add(f.name, body); err != nil {
			return nil, err
		}
	}

	if missing {
		body, err := render(testsFile.Name, appData{Module: m.Path, SQLite: r.SQLite, PostgreSQL: postgres})
		if err != nil {
			return nil, err
		}
		if err := p.Add(testsFile.Path, body); err != nil {
			return nil, err
		}
	}

	route, cli, mcp, ws := "/"+Kebab(r.Plural), Kebab(r.Plural), Snake(r.Plural), Camel(r.Plural)
	var binds []string
	group, auth, note := findGroup(m.Root), hasAuth(m.Root), ""
	for _, c := range []struct {
		fn, summary, method, path, verb string
	}{
		{"Create", "creates " + r.A + " " + words1(mr.Name), "POST", route, "create"},
		{"Get", "returns " + r.A + " " + words1(mr.Name), "GET", route + "/{id}", "get"},
		{"List", "lists the " + strings.Join(words(r.Plural), " "), "GET", route, "list"},
		{"Update", "updates " + r.A + " " + words1(mr.Name), "PATCH", route + "/{id}", "update"},
		{"Delete", "deletes " + r.A + " " + words1(mr.Name), "DELETE", route + "/{id}", "delete"},
	} {
		cmd := Command{Package: r.Package, Func: c.fn, Summary: c.summary, Group: group, Auth: auth && !owned}
		for _, ch := range mr.Channels {
			switch ch {
			case "http":
				cmd.HTTP = c.method + " " + c.path
			case "cli":
				cmd.CLI = cli + " " + c.verb
			case "mcp":
				cmd.MCP = mcp + "_" + c.verb
			case "ws":
				cmd.WS = ws + "." + c.verb
			}
		}
		binds = append(binds, cmd.Bind())
		note = cmd.authNote()
		cmd.Import = r.Import
		p.Registrations = append(p.Registrations, cmd.registration())
	}
	fmt.Fprintf(&next, "Register the commands in routes.Register, importing %q:\n\n\t%s\n", r.Import, strings.Join(binds, "\n\t"))
	var after strings.Builder
	if len(mr.Channels) == 0 {
		fmt.Fprintf(&after, "\nThey are bound to no channel yet: --channels=%s adds the bindings.\n", strings.Join(ResourceChannels, ","))
	}
	if note != "" {
		after.WriteString("\n" + note)
	}
	if owned {
		after.WriteString("\nA record belongs to the user who creates it, and nobody else finds it: --shared writes commands for records that every logged-in user reads and changes.\n")
	}
	if r.SQLite {
		fmt.Fprintf(&after, "\nIts test runs on a database in memory or, with DATABASE_URL set, on that one in a schema (a file on SQLite) of its own, once the migration is in migrations.All:\n\n\tgo test ./%s\n", r.Package)
	} else {
		fmt.Fprintf(&after, "\nIts test runs against DATABASE_URL, in a schema of its own, once the migration is in migrations.All:\n\n\tDATABASE_URL=postgres://... go test ./%s\n", r.Package)
	}
	p.Next = next.String() + after.String()
	p.After = strings.TrimPrefix(after.String(), "\n")
	return p, nil
}

func words1(name string) string { return strings.Join(words(name), " ") }

// readModel reads the fields of type name in the package in dir that the
// resource commands can write: exported, not embedded, not a relationship,
// of a type a column holds. It also returns which of ID, CreatedAt,
// UpdatedAt and DeletedAt it declares.
func readModel(dir, name string) (string, []field, map[string]bool, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return "", nil, nil, fmt.Errorf("models.%s does not exist: add model to --with", name)
	}
	fset := token.NewFileSet()
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".go") || strings.HasSuffix(e.Name(), "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, filepath.Join(dir, e.Name()), nil, parser.SkipObjectResolution)
		if err != nil {
			return "", nil, nil, err
		}
		for _, decl := range f.Decls {
			gd, ok := decl.(*ast.GenDecl)
			if !ok {
				continue
			}
			for _, spec := range gd.Specs {
				ts, ok := spec.(*ast.TypeSpec)
				if !ok || ts.Name.Name != name {
					continue
				}
				st, ok := ts.Type.(*ast.StructType)
				if !ok {
					return "", nil, nil, fmt.Errorf("models.%s is not a struct", name)
				}
				fields, stamps := modelFields(st)
				if !stamps["ID"] {
					return "", nil, nil, fmt.Errorf("models.%s has no ID field: the commands find records by ID", name)
				}
				return f.Name.Name, fields, stamps, nil
			}
		}
	}
	return "", nil, nil, fmt.Errorf("%s declares no %s: add model to --with", path.Base(dir), name)
}

var columnTypes = map[string]bool{"string": true, "bool": true, "int": true, "int32": true, "int64": true, "float64": true, "time.Time": true}

func modelFields(st *ast.StructType) ([]field, map[string]bool) {
	var out []field
	stamps := map[string]bool{}
	for _, f := range st.Fields.List {
		if len(f.Names) == 0 {
			continue
		}
		typ := exprString(f.Type)
		var tag reflect.StructTag
		if f.Tag != nil {
			if s, err := strconv.Unquote(f.Tag.Value); err == nil {
				tag = reflect.StructTag(s)
			}
		}
		db, _ := tag.Lookup("db")
		col, opts, _ := strings.Cut(db, ",")
		if _, ok := tag.Lookup("model"); ok || col == "-" || strings.Contains(opts, "json") {
			continue
		}
		for _, n := range f.Names {
			switch n.Name {
			case "ID", "CreatedAt", "UpdatedAt", "DeletedAt":
				stamps[n.Name] = true
				continue
			}
			if !n.IsExported() || !columnTypes[strings.TrimPrefix(typ, "*")] {
				continue
			}
			c := col
			if c == "" {
				c = Snake(n.Name)
			}
			fd := field{Name: n.Name, Type: typ, Column: c}
			if typ == "string" {
				fd.Validate = "required,max=255"
			}
			out = append(out, fd)
		}
	}
	return out, stamps
}

func exprString(e ast.Expr) string {
	switch x := e.(type) {
	case *ast.Ident:
		return x.Name
	case *ast.StarExpr:
		return "*" + exprString(x.X)
	case *ast.SelectorExpr:
		return exprString(x.X) + "." + x.Sel.Name
	}
	return ""
}

// article returns "an" before a word starting with a vowel sound the spelling
// shows (a, e, i, o), and "a" otherwise: "a user" is more common than "an
// umbrella" among model names.
func article(word string) string {
	if word != "" && strings.ContainsRune("aeio", rune(word[0])) {
		return "an"
	}
	return "a"
}
