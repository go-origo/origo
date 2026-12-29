package scaffold

import (
	"bytes"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"maps"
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
	a.tests = slices.ContainsFunc(features, func(f string) bool { return f == "db" || f == "sqlite" || f == "auth" })
	if _, _, err := a.tree.find("bootstrap", BootstrapOptions); err != nil {
		return nil, fmt.Errorf("%w: origo add works in an app laid out by origo new", err)
	}
	var err error
	if a.mod, err = a.tree.read("go.mod"); err != nil {
		return nil, err
	}
	if err := a.scan(); err != nil {
		return nil, err
	}
	recipes, err := a.resolve(features)
	if err != nil {
		return nil, err
	}
	// Every check comes before the first change.
	have := map[string]presence{}
	for _, r := range recipes {
		if r.PostgreSQL && a.data.SQLite {
			if postgres, _ := a.database(); postgres {
				return nil, fmt.Errorf("%s needs PostgreSQL, and DATABASE_URL is SQLite: set it to postgres://... in .env first", r.Name)
			}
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
		if have[r.Name] != own {
			if changed, err = a.add(r, have[r.Name] == added); err != nil {
				return nil, err
			}
		}
		if changed || slices.Contains(features, r.Name) && have[r.Name] == absent {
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
	// imported are the paths the app imported before, and refers what it referred to.
	imported, refers map[string]bool
	links            []Registration // the BootstrapImport ones, which come last
	broker           bool           // one of the recipes is a broker
	tests            bool           // write testsFile, if missing, to an app that has a database already
	manual           []string
}

// appData is what the templates of a Recipe see.
type appData struct {
	Module string
	Snake  string // the last element of the module path, for names on shared servers
	HTTP   bool   // the app has the HTTP channel
	SQLite bool   // its database is SQLite
	// PostgreSQL is set when it is PostgreSQL or, with SQLite, when the app has both drivers.
	PostgreSQL bool
	Auth       bool // auth is being added
	NewModels  bool // it has no models package
	// Prefix comes before the HTTP paths of the generated commands.
	Prefix string
}

// Drivers are the packages of database/ with the app's drivers.
func (d appData) Drivers() []string {
	return projectData{SQLite: d.SQLite, PostgreSQL: d.PostgreSQL}.Drivers()
}

// resolve returns the recipes of features and those they need, in the order of Recipes,
// and sets a.data.
func (a *adder) resolve(features []string) ([]Recipe, error) {
	want := withNeeds(features)
	// An app has one database. Where it lists both drivers, DATABASE_URL picks one.
	postgres, sqlite := a.database()
	switch {
	case slices.Contains(features, "sqlite") && postgres && !sqlite:
		return nil, errors.New("sqlite: the app already has a PostgreSQL database: to move it to SQLite, change the driver in bootstrap, and DATABASE_URL")
	case want["db"] && (sqlite && !postgres || want["sqlite"]):
		delete(want, "db")
		want["sqlite"] = true
	}
	_, opts, err := a.tree.find("bootstrap", BootstrapOptions)
	if err != nil {
		return nil, err
	}
	channels, err := optionsChannels(opts)
	if err != nil {
		return nil, err
	}
	models, declared, err := readPackage(filepath.Join(a.m.Root, "models"))
	if err != nil {
		return nil, err
	}
	base := path.Base(a.m.Path)
	a.data = appData{
		Module: a.m.Path, HTTP: want["http"] || channels["http"], SQLite: want["sqlite"], Auth: want["auth"], NewModels: models == "" || len(declared) == 0,
		Snake: strings.Map(func(r rune) rune {
			if r == '~' || r == '+' {
				return '_'
			}
			return r
		}, Snake(base)),
	}
	if postgres && sqlite {
		a.data.SQLite = a.scheme() == "sqlite"
	} else if !want["db"] && !want["sqlite"] {
		a.data.SQLite = sqlite
	}
	a.data.PostgreSQL = postgres || !a.data.SQLite
	if group := findGroup(a.m.Root); group.Name != "" {
		a.data.Prefix = group.Prefix
	} else if !a.hasHTTPRoutes() {
		a.data.Prefix = apiGroup.Prefix
	}
	return slices.DeleteFunc(slices.Clone(Recipes), func(r Recipe) bool { return !want[r.Name] }), nil
}

// withNeeds returns the names of features and of the recipes they need.
func withNeeds(features []string) map[string]bool {
	want := map[string]bool{}
	for _, f := range features {
		want[f] = true
	}
	for _, r := range slices.Backward(Recipes) { // a recipe comes after those it needs
		for _, n := range r.Needs {
			want[n] = want[n] || want[r.Name]
		}
	}
	return want
}

// optionsChannels lists the channels of the origo.Options literal of src by name, as in http
// for web.New(...). It returns nil when it cannot read them: Channels is not a literal, or the
// literal sets Config.
func optionsChannels(src []byte) (map[string]bool, error) {
	f, err := parser.ParseFile(token.NewFileSet(), "", src, parser.SkipObjectResolution)
	if err != nil {
		return nil, err
	}
	names := map[string]bool{}
	for _, node := range anchorNodes(f, BootstrapOptions) {
		lit := node.(*ast.CompositeLit)
		if setField(lit, "Config") != nil {
			return nil, nil
		}
		kv := setField(lit, "Channels")
		if kv == nil {
			continue
		}
		list, ok := kv.Value.(*ast.CompositeLit)
		if !ok {
			return nil, nil
		}
		for _, el := range list.Elts {
			call, ok := el.(*ast.CallExpr)
			if !ok {
				continue
			}
			if sel, ok := call.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "New" {
				if pkg, ok := sel.X.(*ast.Ident); ok {
					names[pkg.Name] = true
				}
			}
		}
	}
	names["http"] = names["web"]
	return names, nil
}

// scan reads what the Go files of the app import and refer to, without its tests.
func (a *adder) scan() error {
	a.imported, a.refers = map[string]bool{}, map[string]bool{}
	root := a.m.Root
	return filepath.WalkDir(root, func(name string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if name == root {
				return nil
			}
			base := d.Name()
			_, nested := os.Stat(filepath.Join(name, "go.mod"))
			if name == filepath.Join(root, path.Dir(testsFile.Path)) || base[0] == '.' || base[0] == '_' || base == "vendor" || base == "testdata" || base == "node_modules" || nested == nil {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			return nil
		}
		f, err := parser.ParseFile(token.NewFileSet(), name, nil, parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		for _, spec := range f.Imports {
			a.imported[unquote(spec.Path.Value)] = true
		}
		maps.Copy(a.refers, references(f, path.Join(a.m.Path, filepath.ToSlash(rel(root, filepath.Dir(name))))))
		return nil
	})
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

// add plans r and reports whether it changes anything. With again, it only makes the
// edits an earlier run could not.
func (a *adder) add(r Recipe, again bool) (bool, error) {
	changed := false
	files := r.Files
	if again {
		files = nil
	}
	for _, f := range files {
		created, err := a.file(f)
		if err != nil {
			return false, err
		}
		changed = changed || created
	}
	for _, mm := range r.Migrations {
		created, err := a.migration(mm, again)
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
		finished, err := r.finish(a, again)
		if err != nil {
			return false, err
		}
		changed = changed || finished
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
	if f.Path == testsFile.Path && !a.addsTests() {
		return false, nil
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

// addsTests reports whether to write testsFile. An app may do without it, or have a package
// of its own there.
func (a *adder) addsTests() bool {
	postgres, sqlite := a.database()
	missing, err := needsTests(a.m.Root)
	return err == nil && missing && (a.tests || !postgres && !sqlite)
}

// migration plans mm, unless the app has a migration of the same name or again is set, and
// its entry in migrations.All.
func (a *adder) migration(mm MakeMigration, again bool) (bool, error) {
	const dir = "database/migrations"
	_, declared, err := readPackage(filepath.Join(a.m.Root, filepath.FromSlash(dir)))
	if err != nil {
		return false, err
	}
	if fn := Camel(mm.Name); declared[fn] {
		if a.refers[a.m.Path+"/"+dir+"."+fn] {
			return false, nil
		}
		names, err := a.tree.goFiles(dir)
		if err != nil {
			return false, err
		}
		for _, name := range names {
			if full, ok := strings.CutSuffix(path.Base(name), "_"+mm.Name+".go"); ok {
				return a.register(Registration{Dir: dir, Anchor: MigrationsAll, Entry: mm.entry(full + "_" + mm.Name)})
			}
		}
		return false, nil
	}
	if again {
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
	reg.Unless = slices.Clone(reg.Unless)
	for i := range reg.Unless {
		if reg.Unless[i], err = a.render(reg.Unless[i]); err != nil {
			return false, err
		}
		if a.refers[reg.Unless[i]] {
			return false, nil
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
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") || name == testsFile.Path {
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
	for _, reg := range slices.Backward(a.links) { // drivers come after their module
		if a.linked(reg) {
			continue
		}
		if _, err := a.register(reg); err != nil {
			return err
		}
		a.imported[reg.Imports[0].Path] = true
	}
	return nil
}

// linked reports whether the app imports what makes reg needless: one of its Unless, or a
// driver of one, such as mail/resend, which imports it.
func (a *adder) linked(reg Registration) bool {
	return slices.ContainsFunc(reg.Unless, func(p string) bool {
		for im := range a.imported {
			if im == p || strings.HasPrefix(im, p+"/") {
				return true
			}
		}
		return false
	})
}

// byHand describes how to do what r could not, for err.
func (r Registration) byHand(err error) string {
	where := map[Anchor]string{
		RoutesRegister: "to Register in routes", MigrationsAll: "to All in database/migrations",
		BootstrapChannels: "to Channels in bootstrap", AppFields: "to App in app, after core.Core[App]",
		BootstrapConfigure: "to Configure in bootstrap",
		BootstrapImport:    "to the imports of bootstrap",
	}[r.Anchor]
	entry := r.Entry
	switch r.Anchor {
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

// checkAuth refuses an app with users of its own: which of its fields hold what auth
// needs is not for origo to guess.
func checkAuth(a *adder) (presence, error) {
	pkg, models, err := readPackage(filepath.Join(a.m.Root, "models"))
	if err != nil {
		return absent, err
	}
	accounts, _, err := readPackage(filepath.Join(a.m.Root, "accounts"))
	if err != nil {
		return absent, err
	}
	var why string
	switch {
	case a.imported[origoPath+"/auth"] && models["User"] && accounts != "":
		return added, nil
	case a.imported[origoPath+"/auth"]:
		return own, nil
	case models["User"]:
		why = "models already declares User"
	case pkg != "" && pkg != "models":
		why = "models holds package " + pkg
	case accounts != "":
		why = "the app already has a package in accounts"
	default:
		_, err := needsTests(a.m.Root)
		return absent, err
	}
	return absent, fmt.Errorf(`auth: %s, so nothing was changed. To log its users in:

  - give the model the columns id, email, password and remember_token (nullable), and
    the methods of auth.Authenticatable: AuthIdentifier, AuthPassword, AuthRememberToken;
  - embed auth.Auth[App, models.User] in App (app/app.go), after core.Core[App];
  - add commands that call auth.Attempt, auth.Logout and hash.Make;
  - say who may call each command: a field with ext:"auth", WithAuth or Public.

See go doc %s/auth`, why, origoPath)
}

// needsTests reports whether the app in root lacks tests.New, which the tests the generators
// write start with, and fails when it has another package in its place.
func needsTests(root string) (bool, error) {
	dir, want := path.Dir(testsFile.Path), testsFile.Declares
	pkg, declared, err := readPackage(filepath.Join(root, dir))
	switch {
	case err != nil:
		return false, err
	case pkg != "" && pkg != dir:
		return false, fmt.Errorf("%s/ holds package %s, and the generated test starts the app with %s.%s, as origo new writes it: move that package first", dir, pkg, dir, want)
	case declared[want]:
		return false, nil
	case declared["App"] || declared["Options"]:
		return false, fmt.Errorf("%s/ declares App or Options but not %s, and the generated test starts the app with %s.%s, as origo new writes it: rename them first", dir, want, dir, want)
	}
	if _, declared, err := readPackage(filepath.Join(root, "app")); err != nil {
		return false, err
	} else if !declared["App"] {
		return false, fmt.Errorf("app/ has no type App, which %s starts", testsFile.Path)
	}
	switch _, err := os.Lstat(filepath.Join(root, filepath.FromSlash(testsFile.Path))); {
	case err == nil:
		return false, fmt.Errorf("%s exists without %s, and the generated test starts the app with %s.%s, as origo new writes it: rename the file first", testsFile.Path, want, dir, want)
	case !errors.Is(err, fs.ErrNotExist):
		return false, err
	}
	return true, nil
}

// checkBroker refuses a second broker.
func checkBroker(name string) func(*adder) (presence, error) {
	return func(a *adder) (presence, error) {
		_, declared, err := readPackage(filepath.Join(a.m.Root, "bootstrap"))
		if err != nil {
			return absent, err
		}
		another := a.broker
		a.broker = true
		switch imported := a.imported[origoPath+"/broker/"+name]; {
		case another, declared["broker"] && !imported:
			return absent, fmt.Errorf("broker/%s: an app has one broker, and bootstrap declares another", name)
		case declared["broker"]:
			return added, nil
		case imported:
			return own, nil
		}
		return absent, nil
	}
}

// finishAuth registers the commands of accounts, and lets guests call the example command
// of origo new: with auth, every command that clients reach says who may call it.
func finishAuth(a *adder, again bool) (bool, error) {
	if !again {
		if err := a.sessionsInDatabase(); err != nil {
			return false, err
		}
	}
	group := findGroup(a.m.Root)
	var lines []string
	if group.Name == "" {
		group.Name = "a"
		if a.data.Prefix != "" { // the first HTTP commands of the app
			group = apiGroup
			lines = append(lines, fmt.Sprintf("%s := a.HTTP(%q).Branch()", group.Name, group.Prefix))
		}
	}
	_, declared, err := readPackage(filepath.Join(a.m.Root, "accounts"))
	if err != nil {
		return false, err
	}
	bound, wired := 0, false
	for _, c := range []struct{ guard, http, fn, summary string }{
		{".Public().With(accounts.LimitRegister)", "POST /register", "Register", "creates an account and logs it in"},
		{".Public()", "POST /login", "Login", "logs a user in"},
		{".WithAuth()", "POST /logout", "Logout", "logs the user out"},
		{"", "GET /me", "Me", "returns the logged-in user"},
	} {
		wired = wired || a.refers[a.m.Path+"/accounts."+c.fn]
		if again && !declared[c.fn] {
			continue
		}
		if again && !declared["LimitRegister"] {
			c.guard = strings.TrimSuffix(c.guard, ".With(accounts.LimitRegister)")
		}
		bound++
		lines = append(lines, Command{
			Package: "accounts", Func: c.fn, Summary: c.summary, HTTP: c.http, Group: Group{Name: group.Name + c.guard},
		}.Bind())
	}
	changed := false
	if bound > 0 && !wired { // an app with some of them left the others out, such as Register
		changed, err = a.register(Registration{Dir: "routes", Anchor: RoutesRegister, Entry: strings.Join(lines, "\n\t"), Imports: []Import{
			{Path: origoPath + "/core"}, {Path: "{{.Module}}/accounts"},
		}})
		if err != nil {
			return false, err
		}
	}
	published, err := a.publish("hello.Greet", "accounts", again)
	return changed || published, err
}

// publish puts the command example behind Public, and lists the others of routes.Register
// that clients reach and nobody said who may call, but those of the package own. It reports
// whether it changes routes. With again, the inputs of commands may say who.
func (a *adder) publish(example, own string, again bool) (bool, error) {
	name, src, err := a.tree.find("routes", RoutesRegister)
	if err != nil {
		return false, nil //nolint:nilerr // register reported it
	}
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, name, src, parser.ParseComments|parser.SkipObjectResolution)
	if err != nil {
		return false, err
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
		} else if !strings.HasPrefix(cmd, own+".") && (!again || !a.takesExt(f, c.command)) {
			open = append(open, cmd)
		}
	}
	if len(open) > 0 {
		a.manual = append(a.manual, fmt.Sprintf("%s does not say who may call %s, so the app does not start.\n"+
			"Put each behind Public or WithAuth, as in api.Public().HTTP(...), or give its input the user:\n\n\tUser models.User `ext:\"auth\"`\n", name, strings.Join(open, ", ")))
	}
	if len(s.changes) == 0 {
		return false, nil
	}
	out, err := s.apply()
	if err != nil {
		return false, err
	}
	return true, a.tree.change(name, out, "Public() on "+example)
}

// takesExt reports whether the input of the command e, a function that the routes file f
// names, may take the user: it has a field with an ext tag or an embedded one, or its
// source is not in the app.
func (a *adder) takesExt(f *ast.File, e ast.Expr) bool {
	sel, ok := e.(*ast.SelectorExpr)
	if !ok {
		return true
	}
	pkg, ok := sel.X.(*ast.Ident)
	if !ok {
		return true
	}
	dir := ""
	for _, spec := range f.Imports {
		if p := unquote(spec.Path.Value); importName(spec.Name, p) == pkg.Name {
			dir, _ = strings.CutPrefix(p, a.m.Path+"/")
		}
	}
	names, err := a.tree.goFiles(dir)
	if err != nil {
		return true
	}
	var input string
	structs := map[string]*ast.StructType{}
	for _, name := range names {
		src, err := a.tree.read(name)
		if err != nil {
			return true
		}
		file, err := parser.ParseFile(token.NewFileSet(), name, src, parser.SkipObjectResolution)
		if err != nil {
			return true
		}
		for _, d := range file.Decls {
			switch d := d.(type) {
			case *ast.FuncDecl:
				if d.Recv != nil || d.Name.Name != sel.Sel.Name || len(d.Type.Params.List) < 2 {
					continue
				}
				switch t := d.Type.Params.List[1].Type.(type) {
				case *ast.Ident:
					input = t.Name
				case *ast.SelectorExpr:
					if isSel(t, "core", "NoInput") {
						return false
					}
				}
			case *ast.GenDecl:
				for _, spec := range d.Specs {
					if ts, ok := spec.(*ast.TypeSpec); ok {
						if st, ok := ts.Type.(*ast.StructType); ok {
							structs[ts.Name.Name] = st
						}
					}
				}
			}
		}
	}
	st := structs[input]
	return st == nil || slices.ContainsFunc(st.Fields.List, func(fd *ast.Field) bool {
		return len(fd.Names) == 0 || fd.Tag != nil && strings.Contains(fd.Tag.Value, "ext:")
	})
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
	return err == nil && bytes.Contains(squash(src), squash([]byte(".HTTP(")))
}
