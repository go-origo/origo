package scaffold

import (
	"cmp"
	"crypto/sha256"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// migrationLayout is the time at the start of a migration name, as
// database/migrate parses it.
const migrationLayout = "2006_01_02_150405"

// MakeMigration describes the migration origo make:migration generates.
type MakeMigration struct {
	Name string // lower snake case, such as create_posts_table
	Dir  string // relative to the module root, database/migrations by default
	// Create and Table name the table the migration creates or changes,
	// instead of the one its name gives.
	Create, Table string
	Now           time.Time
	// fields are the columns a create migration adds besides id and the timestamps.
	fields []field
	// call replaces the body with a call of a module's own migration, which imports and
	// doc describe; noTransaction is for one that can't run in a transaction.
	call, doc     string
	imports       []Import
	noTransaction bool
	// pkg is the package of Dir when it is not on disk yet.
	pkg string
}

var (
	createTable = regexp.MustCompile(`^create_([a-z][a-z0-9_]*)_table$`)
	changeTable = regexp.MustCompile(`^(?:add|remove|drop|rename|change|alter|update)_[a-z0-9_]*_(?:to|from|in|on)_([a-z][a-z0-9_]*)_table$`)
)

// NewMigration plans a migration file and prints the entry to add to the
// package's All.
func NewMigration(m Module, mm MakeMigration) (*Plan, error) {
	p := &Plan{}
	entry, err := mm.add(m, p)
	if err != nil {
		return nil, err
	}
	p.Next = entry
	return p, nil
}

func (mm MakeMigration) add(m Module, p *Plan) (string, error) {
	if mm.Name == "" || mm.Name[0] < 'a' || mm.Name[0] > 'z' || strings.Trim(mm.Name, "abcdefghijklmnopqrstuvwxyz0123456789_") != "" {
		return "", fmt.Errorf("%q: a migration name is lower snake case, such as create_posts_table", mm.Name)
	}
	if mm.Create != "" && mm.Table != "" {
		return "", errors.New("--create and --table: give one")
	}
	if mm.Dir == "" {
		mm.Dir = "database/migrations"
	}
	if err := relDir(mm.Dir); err != nil {
		return "", err
	}
	data := struct {
		Package, Func, Name, Table, Call, Doc string
		Create, NewPackage                    bool
		Fields                                []field
		Imports                               []Import
	}{Func: Camel(mm.Name), Name: mm.Name, Call: mm.call, Doc: mm.doc, Fields: mm.fields, Imports: mm.imports}
	switch {
	case mm.call != "":
	case mm.Create != "":
		data.Table, data.Create = mm.Create, true
	case mm.Table != "":
		data.Table = mm.Table
	default:
		if g := createTable.FindStringSubmatch(mm.Name); g != nil {
			data.Table, data.Create = g[1], true
		} else if g := changeTable.FindStringSubmatch(mm.Name); g != nil {
			data.Table = g[1]
		}
	}
	pkg, declared, err := readPackage(filepath.Join(m.Root, filepath.FromSlash(mm.Dir)))
	if err != nil {
		return "", err
	}
	pkg = cmp.Or(pkg, mm.pkg)
	data.Package, data.NewPackage = packageName(pkg, mm.Dir), pkg == ""
	if !token.IsIdentifier(data.Package) {
		return "", fmt.Errorf("%q: not a usable package name", path.Base(mm.Dir))
	}
	if declared[data.Func] {
		return "", fmt.Errorf("%s already declares %s: name the migration differently", mm.Dir, data.Func)
	}
	// The time is the version Goose records, so it must be unique in the
	// directory: a migration made in the same second moves to the next free one.
	used, err := usedStamps(filepath.Join(m.Root, filepath.FromSlash(mm.Dir)))
	if err != nil {
		return "", err
	}
	at := mm.Now.UTC().Truncate(time.Second)
	for used[at.Format(migrationLayout)] {
		at = at.Add(time.Second)
	}
	full := at.Format(migrationLayout) + "_" + mm.Name
	body, err := render("db/migration.go.tmpl", data)
	if err != nil {
		return "", err
	}
	if err := p.Add(mm.Dir+"/"+full+".go", body); err != nil {
		return "", err
	}
	entry := mm.entry(full)
	p.Registrations = append(p.Registrations, Registration{Dir: mm.Dir, Anchor: MigrationsAll, Entry: entry})
	return fmt.Sprintf("Add it to %s.All in %s:\n\n\t%s,\n", data.Package, mm.Dir, entry), nil
}

// entry is the element of All for mm, whose file is full.go.
func (mm MakeMigration) entry(full string) string {
	entry := fmt.Sprintf("{Name: %s, Run: %s", strconv.Quote(full), Camel(mm.Name))
	if mm.noTransaction {
		entry += ", NoTransaction: true"
	}
	return entry + "}"
}

// MakeModel describes the model origo make:model generates.
type MakeModel struct {
	Name       string // an exported Go type, such as Post
	Dir        string // models by default
	Migration  bool
	Factory    bool
	FactoryDir string // database/factories by default
	// MigrationDir is where --migration writes, database/migrations by default.
	MigrationDir string
	Now          time.Time
	// fields are the columns besides ID and the timestamps, in the model, its
	// migration and its factory.
	fields []field
}

// NewModel plans a model, and with Migration and Factory its migration and
// factory, as one plan: a collision in any of them writes none.
func NewModel(m Module, mm MakeModel) (*Plan, error) {
	if !token.IsIdentifier(mm.Name) || !token.IsExported(mm.Name) {
		return nil, fmt.Errorf("%q: a model is an exported Go type, such as Post", mm.Name)
	}
	if mm.Dir == "" {
		mm.Dir = "models"
	}
	if mm.FactoryDir == "" {
		mm.FactoryDir = "database/factories"
	}
	for _, dir := range []string{mm.Dir, mm.FactoryDir} {
		if err := relDir(dir); err != nil {
			return nil, err
		}
	}
	pkg, declared, err := readPackage(filepath.Join(m.Root, filepath.FromSlash(mm.Dir)))
	if err != nil {
		return nil, err
	}
	data := struct {
		Package, Type, Table      string
		ModelPackage, ModelImport string
		ModelAlias, NewPackage    bool
		Fields                    []field
	}{Package: packageName(pkg, mm.Dir), Type: mm.Name, Table: Table(mm.Name), Fields: mm.fields, NewPackage: pkg == ""}
	if pkg == "main" {
		return nil, fmt.Errorf("%s is package main, which cannot be imported", mm.Dir)
	}
	if declared[mm.Name] {
		return nil, fmt.Errorf("%s already declares %s", mm.Dir, mm.Name)
	}
	data.ModelPackage, data.ModelImport, data.ModelAlias = data.Package, m.Path+"/"+mm.Dir, data.Package != path.Base(mm.Dir)
	p := &Plan{}
	body, err := render("db/model.go.tmpl", data)
	if err != nil {
		return nil, err
	}
	if err := p.Add(mm.Dir+"/"+Snake(mm.Name)+".go", body); err != nil {
		return nil, err
	}
	var next strings.Builder
	entry := fmt.Sprintf("model.Of[%s.%s]()", data.Package, mm.Name)
	fmt.Fprintf(&next, "Add it to db.Config.Models (c.Models in bootstrap/bootstrap.go), importing %q and \"github.com/go-origo/origo/database/model\":\n\n\t%s,\n", data.ModelImport, entry)
	modelImport := Import{Path: data.ModelImport}
	if data.ModelAlias {
		modelImport.Name = data.Package
	}
	p.Registrations = append(p.Registrations, Registration{Dir: "bootstrap", Anchor: BootstrapModels, Entry: entry, Imports: []Import{
		{Path: "github.com/go-origo/origo/database/model"}, modelImport,
	}})
	if mm.Migration {
		entry, err := MakeMigration{Name: "create_" + data.Table + "_table", Dir: mm.MigrationDir, Now: mm.Now, fields: mm.fields}.add(m, p)
		if err != nil {
			return nil, err
		}
		next.WriteString("\n" + entry)
	}
	if mm.Factory {
		fpkg, fdeclared, err := readPackage(filepath.Join(m.Root, filepath.FromSlash(mm.FactoryDir)))
		if err != nil {
			return nil, err
		}
		if fdeclared[mm.Name] {
			return nil, fmt.Errorf("%s already declares %s", mm.FactoryDir, mm.Name)
		}
		fdata := data
		fdata.Package, fdata.NewPackage = packageName(fpkg, mm.FactoryDir), fpkg == ""
		if fdata.Package == data.ModelPackage {
			return nil, fmt.Errorf("--factory-dir %s: the factories need a package other than the model's", mm.FactoryDir)
		}
		body, err := render("db/factory.go.tmpl", fdata)
		if err != nil {
			return nil, err
		}
		if err := p.Add(mm.FactoryDir+"/"+Snake(mm.Name)+".go", body); err != nil {
			return nil, err
		}
	}
	p.Next = next.String()
	return p, nil
}

// MigrationFile is a migration in database/migrations, as its file is now.
type MigrationFile struct {
	Name string
	Sum  [sha256.Size]byte
	// Empty is set while the migration changes nothing, as make:migration writes one that
	// does not create a table.
	Empty bool
}

// MigrationFiles returns the migrations in database/migrations of the module in root. It
// leaves out a file that does not parse, which the compiler reports.
func MigrationFiles(root string) []MigrationFile {
	dir := filepath.Join(root, "database", "migrations")
	entries, _ := os.ReadDir(dir)
	var out []MigrationFile
	for _, e := range entries {
		name, ok := strings.CutSuffix(e.Name(), ".go")
		if !ok || strings.HasSuffix(name, "_test") || len(name) <= len(migrationLayout) {
			continue
		}
		if _, err := time.Parse(migrationLayout, name[:len(migrationLayout)]); err != nil {
			continue
		}
		src, err := os.ReadFile(filepath.Join(dir, e.Name())) //nolint:gosec // G304: a file of the module the user runs origo in
		if err != nil {
			continue
		}
		f, err := parser.ParseFile(token.NewFileSet(), "", src, parser.SkipObjectResolution)
		if err != nil {
			continue
		}
		out = append(out, MigrationFile{Name: name, Sum: sha256.Sum256(src), Empty: emptyMigration(f, Camel(name[len(migrationLayout)+1:]))})
	}
	return out
}

// emptyMigration reports whether all the function fn of f does is return nil, or call
// schema.Table with a function without a body.
func emptyMigration(f *ast.File, fn string) bool {
	for _, decl := range f.Decls {
		d, ok := decl.(*ast.FuncDecl)
		if !ok || d.Name.Name != fn || d.Body == nil || len(d.Body.List) != 1 {
			continue
		}
		ret, ok := d.Body.List[0].(*ast.ReturnStmt)
		if !ok || len(ret.Results) != 1 {
			return false
		}
		switch x := ret.Results[0].(type) {
		case *ast.Ident:
			return x.Name == "nil"
		case *ast.CallExpr:
			if len(x.Args) == 0 {
				return false
			}
			define, ok := x.Args[len(x.Args)-1].(*ast.FuncLit)
			return ok && len(define.Body.List) == 0
		}
	}
	return false
}

// usedStamps returns the times that start the names of the files in dir.
func usedStamps(dir string) (map[string]bool, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	used := map[string]bool{}
	for _, e := range entries {
		if len(e.Name()) > len(migrationLayout) {
			stamp := e.Name()[:len(migrationLayout)]
			if _, err := time.Parse(migrationLayout, stamp); err == nil {
				used[stamp] = true
			}
		}
	}
	return used, nil
}

func relDir(dir string) error {
	if path.Clean(dir) != dir || path.IsAbs(dir) || dir == "." || dir == ".." || strings.HasPrefix(dir, "../") || strings.Contains(dir, `\`) {
		return fmt.Errorf("%q: want a directory inside the module, such as database/migrations", dir)
	}
	return nil
}

// packageName is the name of the package in dir, or the one its last element
// gives when it holds no Go file yet.
func packageName(existing, dir string) string {
	if existing != "" {
		return existing
	}
	return strings.ToLower(strings.NewReplacer("-", "", ".", "").Replace(path.Base(dir)))
}
