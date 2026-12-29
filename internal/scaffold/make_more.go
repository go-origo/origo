package scaffold

import (
	"cmp"
	"errors"
	"fmt"
	"path"
	"path/filepath"
	"strconv"
	"strings"
)

// MakeEvent describes the event origo make:event generates.
type MakeEvent struct {
	Ref     string // <package dir>.<Name>, such as todos.Completed
	Keyed   bool   // a KeyedEvent, dispatched and subscribed per key
	Summary string // completes "dispatched when ...", without the final period
}

// MakeMiddleware describes the middleware origo make:middleware generates.
type MakeMiddleware struct {
	Ref     string // <package dir>.<Name>, such as auth.RequireAdmin
	Summary string // completes "middleware that ...", without the final period
}

// MakeJob describes the scheduled command origo make:job generates.
type MakeJob struct {
	Ref      string // <package dir>.<Name>, such as todos.PurgeExpired
	Schedule string // the cron expression of its registration, @every 1h by default
	Summary  string
}

// MakeModule describes the module origo make:module generates.
type MakeModule struct {
	// Dir is the package directory relative to the module root, such as
	// payments or internal/payments; its last element names the module.
	Dir string
}

// generated is the data of the make:event, make:middleware and make:job templates.
type generated struct {
	Package, Import, Name, Summary string
	Alias                          bool
	Payload, Event                 string
	Keyed                          bool
	Output                         string
	Prefix                         string
	// NewPackage marks the file as the first of its package, which then
	// carries the package comment.
	NewPackage bool
}

func (r ref) generated(m Module) generated {
	return generated{Package: r.pkg, Import: r.importPath(m), Alias: r.alias(), Name: r.name, NewPackage: r.isNew}
}

// addPair adds the source file and the test of a generator, named after name.
func addPair(p *Plan, dir, name, tmpl string, data any) error {
	for _, f := range []struct{ name, tmpl string }{
		{dir + "/" + name + ".go", "make/" + tmpl + ".go.tmpl"},
		{dir + "/" + name + "_test.go", "make/" + tmpl + "_test.go.tmpl"},
	} {
		body, err := render(f.tmpl, data)
		if err != nil {
			return err
		}
		if err := p.Add(f.name, body); err != nil {
			return err
		}
	}
	return nil
}

// NewEvent plans an event, its payload type and a test that dispatches it to a
// listener, and prints how to listen to it and broadcast it.
func NewEvent(m Module, me MakeEvent) (*Plan, error) {
	r, err := resolveRef(m, me.Ref, "the event is an exported Go variable, such as Completed", "todos.Completed")
	if err != nil {
		return nil, err
	}
	d := r.generated(m)
	d.Payload, d.Keyed, d.Summary = r.name+"Payload", me.Keyed, me.Summary
	d.Event = Snake(path.Base(r.dir)) + "." + Snake(r.name)
	if d.Summary == "" {
		d.Summary = strings.Join(words(r.name), " ")
	}
	if err := r.clash(d.Name, d.Payload, "Test"+d.Name); err != nil {
		return nil, err
	}
	p := &Plan{}
	if err := addPair(p, r.dir, Snake(r.name), "event", d); err != nil {
		return nil, err
	}
	dispatch := fmt.Sprintf("%s.%s.Dispatch(ctx, %s.%s{...})", d.Package, d.Name, d.Package, d.Payload)
	subscribe := strconv.Quote(d.Event)
	if d.Keyed {
		dispatch = fmt.Sprintf("%s.%s.Dispatch(ctx, key, %s.%s{...})", d.Package, d.Name, d.Package, d.Payload)
		subscribe = strconv.Quote(d.Event + "/<key>")
	}
	p.Next = fmt.Sprintf(`Dispatch it from a command, importing %q:

	%s

Listen to it in routes.Register, with a command whose input is the payload:

	a.ON(%s.%s).Command(%s)

To push it to clients, add it to origo.Config.Broadcast in config, and a WS
channel: they subscribe with {"method":"$subscribe","input":{"topic":%s}}.
`, d.Import, dispatch, d.Package, d.Name, "on"+d.Name, subscribe)
	return p, nil
}

// NewMiddleware plans middleware and a test that runs a command behind it.
func NewMiddleware(m Module, mm MakeMiddleware) (*Plan, error) {
	r, err := resolveRef(m, mm.Ref, "the middleware is an exported Go function, such as RequireAdmin", "auth.RequireAdmin")
	if err != nil {
		return nil, err
	}
	d := r.generated(m)
	d.Summary = mm.Summary
	if d.Summary == "" {
		d.Summary = "runs around the commands of a chain"
	}
	if err := r.clash(d.Name, "Test"+d.Name); err != nil {
		return nil, err
	}
	p := &Plan{}
	if err := addPair(p, r.dir, Snake(r.name), "middleware", d); err != nil {
		return nil, err
	}
	p.Next = fmt.Sprintf(`Attach it in routes.Register, importing %[1]q, to one command or to a
group, or to one channel with WithHTTP, WithCLI, ...:

	%[4]s.With(%[2]s.%[3]s).HTTP("POST /todos").Command(todos.Create)

	group := %[4]s.With(%[2]s.%[3]s)
	group.HTTP("GET /todos").Command(todos.List)
`, d.Import, d.Package, d.Name, cmp.Or(findGroup(m.Root).Name, "a"))
	return p, nil
}

// NewJob plans a command without input that runs on a schedule, and its test.
func NewJob(m Module, mj MakeJob) (*Plan, error) {
	r, err := resolveRef(m, mj.Ref, "the job is an exported Go function, such as PurgeExpired", "todos.PurgeExpired")
	if err != nil {
		return nil, err
	}
	if mj.Schedule == "" {
		mj.Schedule = "@every 1h"
	}
	if strings.ContainsAny(mj.Schedule, "\"`\n") {
		return nil, fmt.Errorf("--schedule %q: want a cron expression, such as \"0 3 * * *\" or \"@every 1h\"", mj.Schedule)
	}
	d := r.generated(m)
	d.Output, d.Summary = r.name+"Output", mj.Summary
	if d.Summary == "" {
		d.Summary = "runs " + strings.Join(words(r.name), " ") + " on a schedule"
	}
	if err := r.clash(d.Name, d.Output, "Test"+d.Name); err != nil {
		return nil, err
	}
	p := &Plan{}
	if err := addPair(p, r.dir, Snake(r.name), "job", d); err != nil {
		return nil, err
	}
	p.Next = fmt.Sprintf(`Schedule it in routes.Register, importing %q:

	a.CRON(%s).Doc(core.Doc{Summary: %s}).Command(%s.%s)

The app needs the cron channel: Cron: &cron.Config{} in origo.Config (config),
importing "github.com/go-origo/origo/cron". "origo schedule:list" shows its
next run, "origo schedule:run %s.%s" runs it now.
`, d.Import, strconv.Quote(mj.Schedule), strconv.Quote(sentence(d.Summary)), d.Package, d.Name, d.Package, d.Name)
	return p, nil
}

// NewModule plans a package that registers an origo module, and its test.
func NewModule(m Module, mm MakeModule) (*Plan, error) {
	dir := strings.TrimSuffix(mm.Dir, "/")
	if dir == "" {
		return nil, errors.New("want the package directory, such as payments or internal/payments")
	}
	if err := relDir(dir); err != nil {
		return nil, err
	}
	name := path.Base(dir)
	if strings.Trim(name, "abcdefghijklmnopqrstuvwxyz0123456789") != "" || name[0] < 'a' || name[0] > 'z' {
		return nil, fmt.Errorf("%q: a module name is lowercase letters and digits, such as payments", name)
	}
	pkg, _, err := readPackage(filepath.Join(m.Root, filepath.FromSlash(dir)))
	if err != nil {
		return nil, err
	}
	if pkg != "" {
		return nil, fmt.Errorf("%s already holds package %s: a module gets a package of its own", dir, pkg)
	}
	d := generated{Package: name, Import: m.Path + "/" + dir, Name: name, Prefix: strings.ToUpper(name)}
	p := &Plan{}
	if err := addPair(p, dir, name, "module", d); err != nil {
		return nil, err
	}
	p.Next = fmt.Sprintf(`Import the package where the app is assembled (bootstrap), so it registers:

	_ %q

or configure it there in Configure, which imports it too:

	origo.Section[%s.Config](cfg).Timeout = 10 * time.Second

Commands read it with %s.From(ctx). Add its variables to .env.example:

	%s_URL=
	%s_TIMEOUT=5s
`, d.Import, d.Package, d.Package, d.Prefix, d.Prefix)
	return p, nil
}
