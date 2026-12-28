package scaffold

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

const (
	envFile     = ".env"
	exampleFile = ".env.example"
	ignoreFile  = ".gitignore"
)

// textFile returns a file that is not Go as the plan leaves it, and whether it exists. A
// link is an error: Write replaces a file, and would cut the link.
func (a *adder) textFile(name string) ([]byte, bool, error) {
	if a.tree.planned[name] == nil {
		info, err := os.Lstat(filepath.Join(a.m.Root, name))
		switch {
		case errors.Is(err, fs.ErrNotExist):
			return nil, false, nil
		case err != nil:
			return nil, false, err
		case !info.Mode().IsRegular():
			return nil, false, fmt.Errorf("%s: not a regular file", name)
		}
	}
	b, err := a.tree.read(name)
	return b, err == nil, err
}

// appendLines adds lines to the end of the text file name, which it creates if needed.
func (a *adder) appendLines(name string, lines ...string) error {
	body, exists, err := a.textFile(name)
	if err != nil {
		a.manual = append(a.manual, fmt.Sprintf("%v.\nAdd to it:\n\n\t%s\n", err, strings.Join(lines, "\n\t")))
		return nil
	}
	if len(body) > 0 && !bytes.HasSuffix(body, []byte("\n")) {
		body = append(slices.Clip(body), '\n')
	}
	body = append(slices.Clip(body), strings.Join(lines, "\n")+"\n"...)
	if !exists {
		a.tree.create(name, body, 0)
		return nil
	}
	return a.tree.change(name, body, strings.TrimLeft(strings.Join(lines, "\n"), "\n"))
}

// example documents the variables of r in .env.example and adds its lines of .gitignore.
// It reports whether it added any.
func (a *adder) example(r Recipe) (bool, error) {
	added := false
	for _, pattern := range r.Ignore {
		pattern, err := a.render(pattern)
		if err != nil {
			return false, err
		}
		ignored, err := a.ignore(pattern)
		if err != nil {
			return false, err
		}
		added = added || ignored
	}
	body, _, err := a.textFile(exampleFile)
	if err != nil {
		body = nil // appendLines reports it
	}
	var lines []string
	for _, v := range r.Env {
		value, err := a.render(v.Example)
		if err != nil {
			return false, err
		}
		line, there := v.Name+"="+value, false
		if v.Optional {
			there = regexp.MustCompile(`(?m)^[ \t#]*` + regexp.QuoteMeta(line) + `[ \t\r]*$`).Match(body)
			line = "# " + line
		} else {
			there = regexp.MustCompile(`(?m)^[ \t#]*` + v.Name + `=`).Match(body)
		}
		if there {
			continue
		}
		if v.Comment != "" {
			comment, err := a.render(v.Comment)
			if err != nil {
				return false, err
			}
			lines = append(lines, "# "+comment)
		}
		lines = append(lines, line)
	}
	if len(lines) == 0 {
		return added, nil
	}
	if len(body) > 0 {
		lines = slices.Insert(lines, 0, "")
	}
	return true, a.appendLines(exampleFile, lines...)
}

// databaseScheme matches a DATABASE_URL up to its driver.
var databaseScheme = regexp.MustCompile(`(?m)^[ \t]*(?:export[ \t]+)?DATABASE_URL[ \t]*[=:][ \t]*["']?(sqlite|postgres|postgresql):`)

// database reports which driver the app's database uses. An app that does not name one yet
// may still say so in .env.example, as after an origo add that left Configure to the user.
func (a *adder) database() (postgres, sqlite bool) {
	postgres, sqlite = a.imported[origoPath+"/database/postgres"], a.imported[origoPath+"/database/sqlite"]
	if postgres || sqlite {
		return postgres, sqlite
	}
	scheme := a.scheme()
	return scheme == "postgres", scheme == "sqlite"
}

// scheme is the driver DATABASE_URL names in .env or else .env.example, sqlite or postgres,
// or "".
func (a *adder) scheme() string {
	for _, name := range []string{envFile, exampleFile} {
		body, _, err := a.textFile(name)
		if err != nil {
			continue
		}
		if m := databaseScheme.FindSubmatch(body); m != nil {
			return strings.TrimSuffix(string(m[1]), "ql")
		}
	}
	return ""
}

// ignore adds pattern to .gitignore unless it is there, and reports whether it did.
func (a *adder) ignore(pattern string) (bool, error) {
	body, _, err := a.textFile(ignoreFile)
	if err == nil {
		for line := range strings.Lines(string(body)) {
			if strings.Trim(strings.TrimSpace(line), "/") == strings.Trim(pattern, "/") {
				return false, nil
			}
		}
	}
	return true, a.appendLines(ignoreFile, pattern)
}

// emptyValue matches what follows the = of an empty variable, quoted or not.
var emptyValue = regexp.MustCompile(`^(?:""|'')?[ \t]*$`)

// The comments of SESSION_DRIVER in .env.example.
const (
	memorySessions   = "memory ends the sessions when the app restarts"
	databaseSessions = "database keeps the sessions in a table"
)

var memoryDriver = regexp.MustCompile(`(?m)^([ \t]*(?:export[ \t]+)?SESSION_DRIVER[ \t]*[=:][ \t]*)["']?memory["']?([ \t\r]*)$`)

// sessionsInDatabase switches an app that got SESSION_DRIVER=memory from the session recipe
// to the table that auth comes with, so that a restart logs nobody out.
func (a *adder) sessionsInDatabase() error {
	for _, name := range []string{exampleFile, envFile} {
		body, exists, err := a.textFile(name)
		if err != nil {
			a.manual = append(a.manual, fmt.Sprintf("%v.\nSet SESSION_DRIVER=database in it, or every restart logs the users out.\n", err))
			continue
		}
		if !exists || !memoryDriver.Match(body) {
			continue
		}
		body = memoryDriver.ReplaceAll(body, []byte("${1}database${2}"))
		body = bytes.Replace(body, []byte("# "+memorySessions+"."), []byte("# "+databaseSessions+"."), 1)
		if err := a.tree.change(name, body, "SESSION_DRIVER=database, was memory"); err != nil {
			return err
		}
	}
	return nil
}

// dotenv sets the variables of recipes in .env: those it lacks, and an empty one that has
// a generated value. A new .env starts as a copy of .env.example.
func (a *adder) dotenv(recipes []Recipe) error {
	var vars []EnvVar
	for _, r := range recipes {
		for _, v := range r.Env {
			if !v.Optional {
				vars = append(vars, v)
			}
		}
	}
	if len(vars) == 0 {
		return nil
	}
	body, exists, err := a.textFile(envFile)
	if err != nil {
		var names []string
		for _, v := range vars {
			names = append(names, v.Name)
		}
		a.manual = append(a.manual, fmt.Sprintf("%v.\nSet in it, as %s shows: %s\n", err, exampleFile, strings.Join(names, ", ")))
		return nil
	}
	if !exists {
		if body, _, err = a.textFile(exampleFile); err != nil {
			body = nil
		}
		// The example may also hold keys of recipes added before.
		for _, r := range Recipes {
			for _, v := range r.Env {
				if v.Generate != nil && !slices.ContainsFunc(vars, func(have EnvVar) bool { return have.Name == v.Name }) &&
					regexp.MustCompile(`(?m)^`+v.Name+`=`).Match(body) {
					vars = append(vars, v)
				}
			}
		}
	}
	var lines []string
	for _, v := range vars {
		var value, shown string
		if v.Generate != nil {
			value, shown = v.Generate(), "(generated)"
		} else if value, err = a.render(v.Example); err != nil {
			return err
		} else {
			shown = value
		}
		set := regexp.MustCompile(`(?m)^[ \t]*(?:export[ \t]+)?` + v.Name + `[ \t]*[=:][ \t]*([^\r\n]*)`)
		switch at := set.FindSubmatchIndex(body); {
		case at == nil && regexp.MustCompile(`(?m)^[ \t#]*`+v.Name+`=`).Match(body):
			continue // commented out
		case at == nil:
			if len(body) > 0 && !bytes.HasSuffix(body, []byte("\n")) {
				body = append(slices.Clip(body), '\n')
			}
			body = append(slices.Clip(body), v.Name+"="+value+"\n"...)
		case v.Generate != nil && emptyValue.Match(body[at[2]:at[3]]):
			body = slices.Concat(body[:at[2]], []byte(value), body[at[3]:])
		default:
			continue
		}
		lines = append(lines, v.Name+"="+shown)
	}
	switch {
	case !exists:
		a.tree.create(envFile, body, 0o600)
	case len(lines) == 0:
		return nil
	default:
		if err := a.tree.change(envFile, body, lines...); err != nil {
			return err
		}
	}
	_, err = a.ignore(envFile)
	return err
}

// commands lists the go commands that fetch the modules of recipes go.mod lacks, and tidy
// it. There are none when the plan changes no Go file and go.mod has them all.
func (a *adder) commands(recipes []Recipe) [][]string {
	var missing []string
	for _, r := range recipes {
		for _, m := range r.Modules {
			if dep := origoPath + "/" + m; !requires(a.mod, dep) && !slices.Contains(missing, dep) {
				missing = append(missing, dep)
			}
		}
	}
	var run [][]string
	if len(missing) > 0 {
		run = append(run, a.fetch(missing))
	}
	for name := range a.tree.planned {
		if strings.HasSuffix(name, ".go") {
			return append(run, []string{"mod", "tidy"})
		}
	}
	if len(run) > 0 {
		run = append(run, []string{"mod", "tidy"})
	}
	return run
}

// fetch is the go command that requires deps: at the version of the origo module go.mod
// requires, or in the checkout it is replaced with, together with the origo modules they
// require in turn.
func (a *adder) fetch(deps []string) []string {
	checkout, ok := replacement(a.mod, origoPath)
	if !ok {
		version := requiredVersion(a.mod, origoPath)
		args := []string{"get"}
		for _, dep := range deps {
			if version != "" {
				dep += "@" + version
			}
			args = append(args, dep)
		}
		return args
	}
	dir := checkout
	if !filepath.IsAbs(dir) {
		dir = filepath.Join(a.m.Root, dir)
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
		if _, ok := replacement(a.mod, dep); !ok {
			args = append(args, "-require="+dep+"@v0.0.0", "-replace="+dep+"="+strings.TrimRight(checkout, "/")+sub)
		}
		mod, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(sub), "go.mod")) //nolint:gosec // G304: a module of the origo checkout go.mod names
		if err != nil {
			continue // go mod tidy reports it
		}
		for line := range strings.Lines(string(mod)) {
			fields := strings.Fields(strings.TrimPrefix(strings.TrimSpace(line), "require "))
			if len(fields) >= 2 && strings.HasPrefix(fields[0], origoPath+"/") && strings.HasPrefix(fields[1], "v") {
				deps = append(deps, fields[0])
			}
		}
	}
	return args
}

// replacement is the directory a replace directive of go.mod points dep at.
func replacement(mod []byte, dep string) (string, bool) {
	for line := range strings.Lines(string(mod)) {
		from, to, ok := strings.Cut(strings.TrimPrefix(strings.TrimSpace(line), "replace "), "=>")
		if fields := strings.Fields(from); !ok || len(fields) == 0 || fields[0] != dep {
			continue
		}
		to = strings.TrimSpace(to)
		if s, err := strconv.Unquote(to); err == nil {
			to = s
		}
		if strings.HasPrefix(to, ".") || filepath.IsAbs(to) || strings.HasPrefix(to, "/") {
			return to, true
		}
	}
	return "", false
}

// requires reports whether go.mod requires dep.
func requires(mod []byte, dep string) bool {
	return requiredVersion(mod, dep) != ""
}

// requiredVersion is the version go.mod requires of dep, in a require block
// or line, or "".
func requiredVersion(mod []byte, dep string) string {
	for line := range strings.Lines(string(mod)) {
		fields := strings.Fields(strings.TrimPrefix(strings.TrimSpace(line), "require "))
		if len(fields) >= 2 && fields[0] == dep && strings.HasPrefix(fields[1], "v") {
			return fields[1]
		}
	}
	return ""
}
