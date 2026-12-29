package scaffold

import (
	"bytes"
	"errors"
	"go/parser"
	"go/token"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"text/template"
	"time"
)

const (
	envFile     = ".env"
	exampleFile = ".env.example"
	ignoreFile  = ".gitignore"
)

// apply adds the recipes of want to the new app p writes. Their edits read it from disk, so
// it is written to a temporary directory first.
func (p *Plan) apply(d projectData, want map[string]bool) error {
	if want["broker/redis"] && want["broker/postgres"] {
		return errors.New("--with: broker/redis and broker/postgres: an app has one broker")
	}
	dir, err := os.MkdirTemp("", "origo-new-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	if err := p.Write(dir); err != nil {
		return err
	}
	a := &adder{tree: newTree(dir), data: d, now: d.Now}
	var modules []string
	for _, r := range Recipes {
		if !want[r.Name] {
			continue
		}
		if err := a.add(r); err != nil {
			return err
		}
		for _, m := range r.Modules {
			if !slices.Contains(modules, origoPath+"/"+m) {
				modules = append(modules, origoPath+"/"+m)
			}
		}
	}
	if err := a.link(p.Files); err != nil {
		return err
	}
	if err := a.dotenv(want); err != nil {
		return err
	}
	if len(modules) > 0 {
		mod, err := a.tree.read("go.mod")
		if err != nil {
			return err
		}
		p.Run = slices.Insert(p.Run, 0, d.fetch(string(mod), modules))
	}
	for i, f := range p.Files {
		if planned := a.tree.planned[f.Path]; planned != nil {
			p.Files[i].Body = planned.after
		}
	}
	p.Files = append(p.Files, a.tree.files()...)
	return nil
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

// adder adds recipes to a new app.
type adder struct {
	tree  *tree
	data  projectData
	now   time.Time      // the version of the next migration
	links []Registration // the BootstrapImport ones, which come last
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

func (a *adder) add(r Recipe) error {
	for _, f := range r.Files {
		if err := a.file(f); err != nil {
			return err
		}
	}
	for _, mm := range r.Migrations {
		if err := a.migration(mm); err != nil {
			return err
		}
	}
	for _, reg := range r.Edits {
		if reg.Anchor == BootstrapImport {
			a.links = append(a.links, reg)
		} else if err := a.register(reg); err != nil {
			return err
		}
	}
	return a.example(r)
}

// file plans the file of f, unless the app has it, as storage/.gitignore with SQLite.
func (a *adder) file(f Template) error {
	if _, err := a.tree.read(f.Path); !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	body, err := render(f.Name, a.data)
	if err != nil {
		return err
	}
	p := &Plan{}
	if err := p.Add(f.Path, body); err != nil {
		return err
	}
	a.tree.create(f.Path, p.Files[0].Body, 0)
	return nil
}

// migration plans mm and its entry in migrations.All.
func (a *adder) migration(mm MakeMigration) error {
	mm.Now = a.now
	a.now = a.now.Add(time.Second) // which is the version of the next one
	p := &Plan{}
	if _, err := mm.add(Module{Root: a.tree.root, Path: a.data.Module}, p); err != nil {
		return err
	}
	a.tree.create(p.Files[0].Path, p.Files[0].Body, 0)
	return a.register(p.Registrations[0])
}

// register plans reg.
func (a *adder) register(reg Registration) error {
	var err error
	if reg.Entry, err = a.render(reg.Entry); err != nil {
		return err
	}
	reg.Imports = slices.Clone(reg.Imports)
	for i := range reg.Imports {
		if reg.Imports[i].Path, err = a.render(reg.Imports[i].Path); err != nil {
			return err
		}
	}
	return a.tree.register(reg)
}

// link imports the modules nothing else in the app, files and the plan, imports.
func (a *adder) link(files []File) error {
	src := map[string][]byte{}
	for _, f := range files {
		src[f.Path] = f.Body
	}
	for name, f := range a.tree.planned {
		src[name] = f.after
	}
	imported := map[string]bool{}
	for name, body := range src {
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") || name == testsFile {
			continue
		}
		file, err := parser.ParseFile(token.NewFileSet(), name, body, parser.ImportsOnly)
		if err != nil {
			return err
		}
		for _, spec := range file.Imports {
			imported[unquote(spec.Path.Value)] = true
		}
	}
	for _, reg := range slices.Backward(a.links) { // drivers come after their module
		// A driver, such as mail/resend, imports its module.
		if slices.ContainsFunc(reg.Unless, func(p string) bool {
			return imported[p] || slices.ContainsFunc(slices.Collect(maps.Keys(imported)), func(im string) bool { return strings.HasPrefix(im, p+"/") })
		}) {
			continue
		}
		if err := a.register(reg); err != nil {
			return err
		}
		imported[reg.Imports[0].Path] = true
	}
	return nil
}

// appendLines adds lines to the end of the text file name.
func (a *adder) appendLines(name string, lines ...string) error {
	body, err := a.tree.read(name)
	if err != nil {
		return err
	}
	return a.tree.change(name, append(slices.Clip(body), strings.Join(lines, "\n")+"\n"...))
}

// example documents the variables of r in .env.example and adds its lines of .gitignore.
func (a *adder) example(r Recipe) error {
	if len(r.Ignore) > 0 {
		if err := a.appendLines(ignoreFile, r.Ignore...); err != nil {
			return err
		}
	}
	if len(r.Env) == 0 {
		return nil
	}
	example, err := a.tree.read(exampleFile)
	if err != nil {
		return err
	}
	lines := []string{""}
	for _, v := range r.Env {
		value, err := a.render(v.Example)
		if err != nil {
			return err
		}
		if v.Optional && bytes.Contains(example, []byte("\n"+v.Name+"="+value+"\n")) {
			continue // auth sets SESSION_DRIVER=database
		}
		if v.Comment != "" {
			comment, err := a.render(v.Comment)
			if err != nil {
				return err
			}
			lines = append(lines, "# "+comment)
		}
		line := v.Name + "=" + value
		if v.Optional {
			line = "# " + line
		}
		lines = append(lines, line)
	}
	if len(lines) == 1 {
		return nil
	}
	return a.appendLines(exampleFile, lines...)
}

// dotenv plans .env: .env.example, with the values that the recipes of want generate.
func (a *adder) dotenv(want map[string]bool) error {
	body, err := a.tree.read(exampleFile)
	if err != nil {
		return err
	}
	for _, r := range Recipes {
		for _, v := range r.Env {
			if want[r.Name] && v.Generate != nil {
				body = regexp.MustCompile(`(?m)^`+v.Name+`=$`).ReplaceAllLiteral(body, []byte(v.Name+"="+v.Generate()))
			}
		}
	}
	a.tree.create(envFile, bytes.Clone(body), 0o600)
	return nil
}

// fetch is the go command that requires deps in mod, the go.mod of the app: at its version
// of origo, or in the checkout of Replace, together with the origo modules they require in
// turn.
func (d projectData) fetch(mod string, deps []string) []string {
	if d.Replace == "" {
		args := []string{"get"}
		for _, dep := range deps {
			args = append(args, dep+"@"+d.Version)
		}
		return args
	}
	args := []string{"mod", "edit"}
	seen := map[string]bool{}
	for len(deps) > 0 {
		dep := deps[0]
		deps = deps[1:]
		if seen[dep] {
			continue
		}
		seen[dep] = true
		sub := strings.TrimPrefix(dep, origoPath)
		if !strings.Contains(mod, "\t"+dep+" => ") {
			args = append(args, "-require="+dep+"@v0.0.0", "-replace="+dep+"="+d.checkout()+sub)
		}
		required, err := os.ReadFile(filepath.Join(d.checkout(), filepath.FromSlash(sub), "go.mod"))
		if err != nil {
			continue // go mod tidy reports it
		}
		for line := range strings.Lines(string(required)) {
			fields := strings.Fields(strings.TrimPrefix(strings.TrimSpace(line), "require "))
			if len(fields) >= 2 && strings.HasPrefix(fields[0], origoPath+"/") && strings.HasPrefix(fields[1], "v") {
				deps = append(deps, fields[0])
			}
		}
	}
	return args
}
