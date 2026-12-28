package scaffold

import (
	"bytes"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"text/template"
	"time"
)

// NewAdd plans what adding features, some of Features, to an app laid out by origo new
// takes: the recipes they need too, the files the app lacks, the edits of the others, the
// variables of .env.example and .env, and the go commands that fetch the modules. What the
// app already has is skipped, so running it twice changes nothing. An edit that finds no
// place, or more than one, is left out and described in Plan.Manual.
func NewAdd(m Module, features []string, now time.Time) (*Plan, error) {
	if len(features) == 0 {
		return nil, fmt.Errorf("want a feature, some of %s", strings.Join(Features, ", "))
	}
	for _, f := range features {
		if !slices.Contains(Features, f) {
			return nil, fmt.Errorf("unknown feature %q, want some of %s", f, strings.Join(Features, ", "))
		}
	}
	a := &adder{m: m, tree: newTree(m.Root), now: now}
	if _, _, err := a.tree.find("config", ConfigOrigo); err != nil {
		return nil, fmt.Errorf("%w: origo add works in an app laid out by origo new", err)
	}
	var err error
	if a.mod, err = a.tree.read("go.mod"); err != nil {
		return nil, err
	}
	if a.imported, err = a.tree.imports(); err != nil {
		return nil, err
	}
	recipes, err := a.resolve(features)
	if err != nil {
		return nil, err
	}
	// Every check comes before the first change.
	have := map[string]bool{}
	for _, r := range recipes {
		if r.PostgreSQL && a.data.SQLite {
			return nil, fmt.Errorf("%s needs PostgreSQL, and this app is on SQLite", r.Name)
		}
		if r.check != nil {
			if have[r.Name], err = r.check(a); err != nil {
				return nil, err
			}
		}
	}
	p := &Plan{}
	var touched []Recipe
	for _, r := range recipes {
		before, changed := len(a.manual), false
		if !have[r.Name] {
			if changed, err = a.add(r); err != nil {
				return nil, err
			}
		}
		if changed || slices.Contains(features, r.Name) && !have[r.Name] {
			touched = append(touched, r)
		}
		switch next, err := a.render(r.Next); {
		case err != nil:
			return nil, err
		case changed:
			p.Next += r.Name + ": " + next + "\n"
		case len(a.manual) == before && slices.Contains(features, r.Name):
			p.Next += r.Name + ": already added.\n"
		}
	}
	if err := a.link(); err != nil {
		return nil, err
	}
	if err := a.dotenv(touched); err != nil {
		return nil, err
	}
	p.Files, p.Edits, p.Manual, p.After = a.tree.files(), a.tree.edits(), a.manual, p.Next
	p.Run = a.commands(recipes)
	return p, nil
}

// adder plans one origo add.
type adder struct {
	m    Module
	tree *tree
	now  time.Time
	mod  []byte // go.mod
	data appData
	// imported are the paths the app imported before.
	imported map[string]bool
	links    []Registration // the BootstrapImport ones, which come last
	broker   bool           // one of the recipes is a broker
	// commandsField is set for an App that embeds migrate.Commands itself.
	commandsField bool
	manual        []string
}

// appData is what the templates of a Recipe see.
type appData struct {
	Module    string
	Snake     string // the last element of the module path, for names on shared servers
	HTTP      bool   // the app has the HTTP channel
	SQLite    bool   // its database is SQLite, not PostgreSQL
	NewModels bool   // it has no models package
	// Prefix comes before the HTTP paths of the generated commands.
	Prefix string
}

// Driver is the package of database/ with the app's driver.
func (d appData) Driver() string { return projectData{SQLite: d.SQLite}.Driver() }

// resolve returns the recipes of features and those they need, in the order of Recipes,
// and sets a.data.
func (a *adder) resolve(features []string) ([]Recipe, error) {
	want := map[string]bool{}
	var need func(name string)
	need = func(name string) {
		if want[name] {
			return
		}
		want[name] = true
		for _, r := range Recipes {
			if r.Name == name {
				for _, n := range r.Needs {
					need(n)
				}
			}
		}
	}
	for _, f := range features {
		need(f)
	}
	// An app has one database, on either driver.
	postgres, sqlite := a.imported[origoPath+"/database/postgres"], a.imported[origoPath+"/database/sqlite"]
	switch {
	case slices.Contains(features, "sqlite") && postgres && !sqlite:
		return nil, errors.New("sqlite: the app already has a PostgreSQL database: to move it to SQLite, change the driver in bootstrap, and DATABASE_URL")
	case want["db"] && (sqlite && !postgres || want["sqlite"]):
		delete(want, "db")
		want["sqlite"] = true
	}
	_, cfg, err := a.tree.find("config", ConfigOrigo)
	if err != nil {
		return nil, err
	}
	keys, err := configKeys(cfg)
	if err != nil {
		return nil, err
	}
	models, declared, err := readPackage(filepath.Join(a.m.Root, "models"))
	if err != nil {
		return nil, err
	}
	base := path.Base(a.m.Path)
	a.data = appData{
		Module: a.m.Path, HTTP: want["http"] || keys["HTTP"], SQLite: want["sqlite"], NewModels: models == "" || len(declared) == 0,
		Snake: strings.Map(func(r rune) rune {
			if r == '~' || r == '+' {
				return '_'
			}
			return r
		}, Snake(base)),
	}
	if !want["db"] && !want["sqlite"] {
		a.data.SQLite = sqlite && !postgres
	}
	if group := findGroup(a.m.Root); group.Name != "" {
		a.data.Prefix = group.Prefix
	} else if !a.hasHTTPRoutes() {
		a.data.Prefix = apiGroup.Prefix
	}
	return slices.DeleteFunc(slices.Clone(Recipes), func(r Recipe) bool { return !want[r.Name] }), nil
}

// configKeys lists the fields the origo.Config literal of src sets.
func configKeys(src []byte) (map[string]bool, error) {
	f, err := parser.ParseFile(token.NewFileSet(), "", src, parser.SkipObjectResolution)
	if err != nil {
		return nil, err
	}
	keys := map[string]bool{}
	for _, node := range anchorNodes(f, ConfigOrigo) {
		for _, el := range node.(*ast.CompositeLit).Elts {
			if kv, ok := el.(*ast.KeyValueExpr); ok {
				if id, ok := kv.Key.(*ast.Ident); ok {
					keys[id.Name] = true
				}
			}
		}
	}
	return keys, nil
}

// imports returns every path that the Go files of the app import, without its tests.
func (t *tree) imports() (map[string]bool, error) {
	paths := map[string]bool{}
	err := filepath.WalkDir(t.root, func(name string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if name == t.root {
				return nil
			}
			base := d.Name()
			_, nested := os.Stat(filepath.Join(name, "go.mod"))
			if base[0] == '.' || base[0] == '_' || base == "vendor" || base == "testdata" || base == "node_modules" || nested == nil {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			return nil
		}
		f, err := parser.ParseFile(token.NewFileSet(), name, nil, parser.ImportsOnly)
		if err != nil {
			return err
		}
		for _, spec := range f.Imports {
			paths[unquote(spec.Path.Value)] = true
		}
		return nil
	})
	return paths, err
}

// render executes text, a template that sees a.data.
func (a *adder) render(text string) (string, error) {
	if !strings.Contains(text, "{{") {
		return text, nil
	}
	t, err := template.Must(templates.Clone()).New("").Parse(text)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	err = t.Execute(&b, a.data)
	return b.String(), err
}

// add plans r and reports whether it changes anything.
func (a *adder) add(r Recipe) (bool, error) {
	changed := false
	for _, f := range r.Files {
		created, err := a.file(f)
		if err != nil {
			return false, err
		}
		changed = changed || created
	}
	for _, mm := range r.Migrations {
		created, err := a.migration(mm)
		if err != nil {
			return false, err
		}
		changed = changed || created
	}
	for _, reg := range r.Edits {
		if reg.Anchor == BootstrapImport {
			a.links = append(a.links, reg)
			changed = changed || !a.linked(reg)
			continue
		}
		added, err := a.register(reg)
		if err != nil {
			return false, err
		}
		changed = changed || added
	}
	if r.finish != nil {
		if err := r.finish(a); err != nil {
			return false, err
		}
	}
	added, err := a.example(r)
	return changed || added, err
}

// file plans the file of f, unless it exists or its package declares what it would.
func (a *adder) file(f Template) (bool, error) {
	if _, err := a.tree.read(f.Path); err == nil {
		return false, nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return false, err
	}
	_, declared, err := readPackage(filepath.Join(a.m.Root, filepath.FromSlash(path.Dir(f.Path))))
	if err != nil {
		return false, err
	}
	if f.Declares != "" && declared[f.Declares] {
		return false, nil
	}
	body, err := render(f.Name, a.data)
	if err != nil {
		return false, err
	}
	p := &Plan{}
	if err := p.Add(f.Path, body); err != nil {
		return false, err
	}
	a.tree.create(f.Path, p.Files[0].Body, 0)
	return true, nil
}

// migration plans mm and its entry in migrations.All, unless the app has a migration of
// the same name.
func (a *adder) migration(mm MakeMigration) (bool, error) {
	const dir = "database/migrations"
	_, declared, err := readPackage(filepath.Join(a.m.Root, filepath.FromSlash(dir)))
	if err != nil {
		return false, err
	}
	if declared[Camel(mm.Name)] {
		return false, nil
	}
	mm.Now, mm.pkg = a.now, "migrations"
	p := &Plan{}
	if _, err := mm.add(a.m, p); err != nil {
		return false, err
	}
	// The next migration gets a later time, which is its version.
	at, err := time.Parse(migrationLayout, path.Base(p.Files[0].Path)[:len(migrationLayout)])
	if err != nil {
		return false, err
	}
	a.now = at.Add(time.Second)
	a.tree.create(p.Files[0].Path, p.Files[0].Body, 0)
	_, err = a.register(p.Registrations[0])
	return true, err
}

// register plans reg, and reports whether it changes anything. What it can't add goes to
// a.manual.
func (a *adder) register(reg Registration) (bool, error) {
	var err error
	if reg.Entry, err = a.render(reg.Entry); err != nil {
		return false, err
	}
	reg.Imports = slices.Clone(reg.Imports)
	for i := range reg.Imports {
		if reg.Imports[i].Path, err = a.render(reg.Imports[i].Path); err != nil {
			return false, err
		}
	}
	before := a.tree.lines()
	if err := a.tree.register(reg); err != nil {
		a.manual = append(a.manual, reg.byHand(err))
		for _, im := range reg.Imports { // that edit imports them, so nothing else has to
			a.imported[im.Path] = true
		}
		return false, nil
	}
	return a.tree.lines() > before, nil
}

// link imports the modules nothing else in the app imports.
func (a *adder) link() error {
	for name, f := range a.tree.planned {
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(token.NewFileSet(), name, f.after, parser.ImportsOnly)
		if err != nil {
			return err
		}
		for _, spec := range file.Imports {
			a.imported[unquote(spec.Path.Value)] = true
		}
	}
	for _, reg := range a.links {
		if a.linked(reg) {
			continue
		}
		if _, err := a.register(reg); err != nil {
			return err
		}
	}
	return nil
}

func (a *adder) linked(reg Registration) bool {
	return slices.ContainsFunc(reg.Unless, func(p string) bool { return a.imported[p] })
}

// byHand describes how to do what r could not, for err.
func (r Registration) byHand(err error) string {
	where := map[Anchor]string{
		RoutesRegister: "to Register in routes", MigrationsAll: "to All in database/migrations", BootstrapModels: "to c.Models in bootstrap",
		ConfigOrigo: "to origo.Config in config", ConfigChannels: "to Channels of origo.Config in config", AppFields: "to App in app, after core.Core[App]",
		BootstrapApp: "to App: app.App{...} in bootstrap", BootstrapConfigure: "to Configure in bootstrap", BootstrapDrivers: "to Configure in bootstrap",
		BootstrapImport: "to the imports of bootstrap",
	}[r.Anchor]
	entry := r.Entry
	switch r.Anchor {
	case BootstrapDrivers:
		pkg := path.Base(r.Of)
		entry = fmt.Sprintf("origo.Section[%s.Config](cfg).Drivers = []%s.Driver{%s}", pkg, pkg, entry)
	case BootstrapImport:
		entry = r.Imports[0].String()
	case RoutesRegister, AppFields, BootstrapConfigure:
	default:
		entry += ","
	}
	if r.Anchor != RoutesRegister { // whose entries have the indentation of the body
		entry = strings.ReplaceAll(entry, "\n", "\n\t")
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%v.\nAdd %s:\n\n\t%s\n", err, where, entry)
	if r.Anchor != BootstrapImport && len(r.Imports) > 0 {
		b.WriteString("\nimporting:\n\n")
		for _, im := range r.Imports {
			fmt.Fprintf(&b, "\t%s\n", im)
		}
	}
	return b.String()
}

// checkDatabase finds the database of an app older than app.Migrations, which embeds
// migrate.Commands itself.
func checkDatabase(a *adder) (bool, error) {
	_, src, err := a.tree.find("app", AppFields)
	if err != nil {
		return false, nil //nolint:nilerr // register reports it
	}
	f, err := parser.ParseFile(token.NewFileSet(), "", src, parser.SkipObjectResolution)
	if err != nil {
		return false, err
	}
	for _, node := range anchorNodes(f, AppFields) {
		for _, fd := range node.(*ast.StructType).Fields.List {
			if ix, ok := fd.Type.(*ast.IndexExpr); ok && len(fd.Names) == 0 && isSel(ix.X, "migrate", "Commands") {
				a.commandsField = true
				return true, nil
			}
		}
	}
	return false, nil
}

// checkAuth refuses an app with users of its own: which of its fields hold what auth
// needs is not for origo to guess.
func checkAuth(a *adder) (bool, error) {
	if a.imported[origoPath+"/auth"] {
		return true, nil
	}
	pkg, models, err := readPackage(filepath.Join(a.m.Root, "models"))
	if err != nil {
		return false, err
	}
	accounts, _, err := readPackage(filepath.Join(a.m.Root, "accounts"))
	if err != nil {
		return false, err
	}
	var why string
	switch {
	case models["User"]:
		why = "models already declares User"
	case pkg != "" && pkg != "models":
		why = "models holds package " + pkg
	case accounts != "":
		why = "the app already has a package in accounts"
	default:
		return false, nil
	}
	return false, fmt.Errorf(`auth: %s, so nothing was changed. To log its users in:

  - give the model the columns id, email, password and remember_token (nullable), and
    the methods of auth.Authenticatable: AuthIdentifier, AuthPassword, AuthRememberToken;
  - embed auth.Auth[App, models.User] in App (app/app.go), after core.Core[App];
  - add commands that call auth.Attempt, auth.Logout and hash.Make;
  - say who may call each command: a field with ext:"auth", WithAuth or Public.

See go doc %s/auth`, why, origoPath)
}

// checkBroker refuses a second broker.
func checkBroker(name string) func(*adder) (bool, error) {
	return func(a *adder) (bool, error) {
		if a.imported[origoPath+"/broker/"+name] {
			return true, nil
		}
		_, declared, err := readPackage(filepath.Join(a.m.Root, "bootstrap"))
		if err == nil && (declared["broker"] || a.broker) {
			err = fmt.Errorf("broker/%s: an app has one broker, and bootstrap declares another", name)
		}
		a.broker = true
		return false, err
	}
}

// finishAuth registers the commands of accounts, and lets guests call the example command
// of origo new: with auth, every command that clients reach says who may call it.
func finishAuth(a *adder) error {
	group := findGroup(a.m.Root)
	var lines []string
	if group.Name == "" {
		group.Name = "a"
		if a.data.Prefix != "" { // the first HTTP commands of the app
			group = apiGroup
			lines = append(lines, fmt.Sprintf("%s := a.HTTP(%q).Branch()", group.Name, group.Prefix))
		}
	}
	for _, c := range []struct{ guard, http, fn, summary string }{
		{".Public()", "POST /register", "Register", "creates an account and logs it in"},
		{".Public()", "POST /login", "Login", "logs a user in"},
		{".WithAuth()", "POST /logout", "Logout", "logs the user out"},
		{"", "GET /me", "Me", "returns the logged-in user"},
	} {
		lines = append(lines, Command{
			Package: "accounts", Func: c.fn, Summary: c.summary, HTTP: c.http, Group: Group{Name: group.Name + c.guard},
		}.Bind())
	}
	_, err := a.register(Registration{Dir: "routes", Anchor: RoutesRegister, Entry: strings.Join(lines, "\n\t"), Imports: []Import{
		{Path: origoPath + "/core"}, {Path: "{{.Module}}/accounts"},
	}})
	if err != nil {
		return err
	}
	if a.commandsField {
		a.manual = append(a.manual, `App embeds migrate.Commands[App], a field that hides Core.Commands from origotest.New, so accounts/accounts_test.go does not compile.
Embed an alias in app instead, and set it in bootstrap as App: app.App{Migrations: migrate.New[app.App](...)}:

	type Migrations = migrate.Commands[App]
`)
	}
	return a.publish("hello.Greet", "accounts")
}

// publish puts the command example behind Public, and lists the others of routes.Register
// that clients reach and nobody said who may call, but those of the package own.
func (a *adder) publish(example, own string) error {
	name, src, err := a.tree.find("routes", RoutesRegister)
	if err != nil {
		return nil //nolint:nilerr // register reported it
	}
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, name, src, parser.ParseComments|parser.SkipObjectResolution)
	if err != nil {
		return err
	}
	s := &source{name: name, src: src, fset: fset, file: f}
	vars := map[string]chain{}
	var open []string
	for _, stmt := range anchorNodes(f, RoutesRegister)[0].(*ast.FuncDecl).Body.List {
		var e ast.Expr
		switch st := stmt.(type) {
		case *ast.ExprStmt:
			e = st.X
		case *ast.AssignStmt:
			if len(st.Lhs) != 1 || len(st.Rhs) != 1 {
				continue
			}
			e = st.Rhs[0]
		default:
			continue
		}
		c := chainOf(e, vars)
		if as, ok := stmt.(*ast.AssignStmt); ok {
			if id, ok := as.Lhs[0].(*ast.Ident); ok {
				vars[id.Name] = c
			}
		}
		if c.root == nil || c.command == nil || c.has("Public", "WithAuth") || !c.has("HTTP", "WS", "MCP", "GRPC") {
			continue
		}
		cmd := s.text(c.command)
		if cmd == example {
			s.insert(s.offset(c.root.End()), ".Public()")
		} else if !strings.HasPrefix(cmd, own+".") {
			open = append(open, cmd)
		}
	}
	if len(open) > 0 {
		a.manual = append(a.manual, fmt.Sprintf("%s does not say who may call %s, so the app does not start.\n"+
			"Put each behind Public or WithAuth, as in api.Public().HTTP(...), or give its input the user:\n\n\tUser models.User `ext:\"auth\"`\n", name, strings.Join(open, ", ")))
	}
	if len(s.changes) == 0 {
		return nil
	}
	out, err := s.apply()
	if err != nil {
		return err
	}
	return a.tree.change(name, out, "Public() on "+example)
}

// chain is a call chain of routes.Register, such as api.HTTP("GET /me").Command(f).
type chain struct {
	root    *ast.Ident // the variable it starts with
	methods []string   // with those of the chain the variable holds
	command ast.Expr   // the argument of Command or Stream, or nil
}

func (c chain) has(methods ...string) bool {
	return slices.ContainsFunc(c.methods, func(m string) bool { return slices.Contains(methods, m) })
}

func chainOf(e ast.Expr, vars map[string]chain) chain {
	var c chain
	for {
		switch x := e.(type) {
		case *ast.CallExpr:
			if sel, ok := x.Fun.(*ast.SelectorExpr); ok {
				if (sel.Sel.Name == "Command" || sel.Sel.Name == "Stream") && len(x.Args) == 1 && c.command == nil {
					c.command = x.Args[0]
				}
				c.methods = append(c.methods, sel.Sel.Name)
				e = sel.X
				continue
			}
		case *ast.Ident:
			c.root = x
			c.methods = append(c.methods, vars[x.Name].methods...)
		}
		return c
	}
}

// hasHTTPRoutes reports whether routes.Register binds anything to HTTP.
func (a *adder) hasHTTPRoutes() bool {
	_, src, err := a.tree.find("routes", RoutesRegister)
	return err == nil && bytes.Contains(squash(src), []byte(".HTTP("))
}
