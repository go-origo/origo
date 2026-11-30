package gowuwu

import (
	"context"
	"fmt"
	"reflect"
	"regexp"
	"runtime"
	"strings"
)

// Only names from an interface called ...Commands are accepted: pkg.TodoCommands.Create, and
// the same with -fm for todo.Create. Go's name doesn't say whether a type is an interface, so
// a struct with such a name would be accepted too.
var methodName = regexp.MustCompile(`\.([\pL_][\pL\pN_]*Commands)\.([\pL_][\pL\pN_]*)$`)

// method returns the key of a command, which is the same for todo.Create and for
// TodoCommands.Create, and its public name: todo.create.
func method(f any) (key, name string, err error) {
	if reflect.ValueOf(f).IsNil() {
		return "", "", fmt.Errorf("the command is nil")
	}
	key = strings.TrimSuffix(runtime.FuncForPC(reflect.ValueOf(f).Pointer()).Name(), "-fm")
	m := methodName.FindStringSubmatch(key)
	if m == nil {
		return "", "", fmt.Errorf("%s doesn't come from an interface called ...Commands: give the value that type, such as var todo TodoCommands = ...", key)
	}
	group := m[1]
	if short := strings.TrimSuffix(group, "Commands"); short != "" {
		group = short // TodoCommands.Create is todo.create
	}
	return key, camel(group) + "." + camel(m[2]), nil
}

// Add adds a command: a method of a value whose type is an interface called ...Commands. Only
// Call can run it, until a channel is connected to it.
//
//	todo := todos.New(db) // a todos.TodoCommands
//	a.Add(todo.Create).Post("/todos")
func (a *Core[S]) Add[A AnyApp, I, O any, L failures](cmd func(*AppCtx[A, I]) (O, Result[L])) *S {
	n := a.open().child()
	if n.parentIsCommand("a command was added to") {
		return spawn[S](n)
	}
	key, name, err := method(cmd)
	if err != nil {
		n.fail("%s: %v", n.core.caller(), err)
	}
	n.cmd = newCommand(n, func(x *AppCtx[A, I]) (O, error) {
		// Not "return cmd(x)": Go 1.27.4 converts the error wrongly there, and errors.Is,
		// errors.As and == can then miss it. The tests cover this.
		out, err := cmd(x)
		return out, err
	})
	if err != nil {
		n.cmd.Name = "invalid at " + n.cmd.At // no more errors about its name
	} else {
		n.cmd.Name = name
	}
	var errs L
	for _, f := range errs.failures() {
		n.cmd.addError(n.declare(f))
	}
	n.core.nodes = append(n.core.nodes, n)
	n.core.added[key] = append(n.core.added[key], n.cmd)
	return spawn[S](n)
}

// addedBelow lists the commands with this key that were added at n or below.
func (n *node) addedBelow(key string) (here []*Command) {
	for _, c := range n.core.added[key] {
		if c.node.below(n) {
			here = append(here, c)
		}
	}
	return here
}

// Command returns a command that was already added here or below, for example by an
// extension, to connect it to channels.
func (a *Core[S]) Command[C any, A AnyApp, I, O any, L failures](cmd func(C, *AppCtx[A, I]) (O, Result[L])) *S {
	n := a.open()
	at := n.core.caller()
	key, name, err := method(cmd)
	here := n.addedBelow(key)
	switch {
	case err != nil:
		n.fail("%s: %v", at, err)
	case len(here) == 0:
		n.fail("%s: %s isn't added here yet: use Add", at, name)
	case len(here) > 1:
		n.fail("%s: %s is added here %d times: use Command on the branch of one", at, name, len(here))
	default:
		return spawn[S](here[0].node)
	}
	lost := n.child() // the chain can go on, but Build fails
	lost.cmd = &Command{node: lost}
	return spawn[S](lost)
}

// Call runs a command from Go, with its rules and validation.
func (a *Core[S]) Call[C any, A AnyApp, I, O any, L failures](ctx context.Context, cmd func(C, *AppCtx[A, I]) (O, Result[L]), in I) (out O, err error) {
	n := a.made()
	if err := n.core.usable(); err != nil {
		return out, err
	}
	key, name, err := method(cmd)
	if err != nil {
		return out, fmt.Errorf("gowuwu: %w", err)
	}
	switch here := n.addedBelow(key); len(here) {
	case 1:
		return direct[I, O](ctx, here[0], in)
	case 0:
		return out, fmt.Errorf("gowuwu: %s isn't added here: use Add", name)
	default:
		return out, fmt.Errorf("gowuwu: %s is added here %d times: use Call on the branch of one", name, len(here))
	}
}

func (a *Core[S]) place() *node { return a.made() }

// CheckAll is for tests. It fails if a method of the interface C was never added to the app,
// which Build can't see.
//
//	gowuwu.CheckAll[todos.TodoCommands](t, app)
func CheckAll[C any](t interface {
	Helper()
	Errorf(format string, args ...any)
}, app interface{ place() *node }) {
	t.Helper()
	c := reflect.TypeFor[C]()
	if c.Kind() != reflect.Interface || !methodName.MatchString("."+c.Name()+".X") {
		t.Errorf("gowuwu: CheckAll needs an interface called ...Commands, not %v", c)
		return
	}
	for m := range c.Methods() {
		if app.place().addedBelow(funcPrefix(c.PkgPath())+c.Name()+"."+m.Name) == nil {
			t.Errorf("%v.%s was never added: add it, or remove it from the interface", c, m.Name)
		}
	}
}
