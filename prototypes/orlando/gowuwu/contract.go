package gowuwu

import (
	"context"
	"fmt"
	"reflect"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
)

type contracts struct {
	impl  map[reflect.Type]any
	seen  []reflect.Type
	added map[string][]*Command
}

var (
	mu           sync.Mutex
	allContracts = map[*core]*contracts{}
)

func (k *core) contracts() *contracts {
	mu.Lock()
	defer mu.Unlock()
	if allContracts[k] == nil {
		allContracts[k] = &contracts{impl: map[reflect.Type]any{}, added: map[string][]*Command{}}
	}
	return allContracts[k]
}

func (k *contracts) see(t reflect.Type) {
	if !slices.Contains(k.seen, t) {
		k.seen = append(k.seen, t)
	}
}

// missing finds methods of a contract that nobody added.
func (k *contracts) missing() (errs []error) {
	for _, t := range k.seen {
		for m := range t.Methods() {
			if k.added[keyOf(t, m.Name)] == nil {
				errs = append(errs, fmt.Errorf("%v.%s isn't added: add it, or remove it from the interface", t, m.Name))
			}
		}
	}
	return errs
}

func keyOf(t reflect.Type, name string) string { return t.PkgPath() + "." + t.Name() + "." + name }

var methodExpr = regexp.MustCompile(`\.([\pL_][\pL\pN_]*)\.([\pL_][\pL\pN_]*)$`)

func method[C any](f any) (key, name string, err error) {
	t := reflect.TypeFor[C]()
	if reflect.ValueOf(f).IsNil() {
		return "", "", fmt.Errorf("the command is nil")
	}
	full := runtime.FuncForPC(reflect.ValueOf(f).Pointer()).Name()
	m := methodExpr.FindStringSubmatch(full)
	if t.Kind() != reflect.Interface || m == nil || m[1] != t.Name() {
		return "", "", fmt.Errorf("%s is not a method of an interface: write Interface.Method", full)
	}
	group := m[1]
	if short := strings.TrimSuffix(group, "Commands"); short != "" {
		group = short // TodoCommands.Create is todo.create
	}
	return keyOf(t, m[2]), camel(group) + "." + camel(m[2]), nil
}

// Bind says what implements an interface. If something is missing, it doesn't compile.
func (a *Core[S]) Bind[C any](impl C) {
	n, t := a.open(), reflect.TypeFor[C]()
	k := n.core.contracts()
	if k.impl[t] != nil {
		n.fail("%s: %v already has an implementation", n.core.caller(), t)
	}
	k.impl[t] = impl
	k.see(t)
}

// Bound checks that every interface has its implementation. OpenAPI doesn't need it.
func (a *Core[S]) Bound() error {
	k := a.made().core.contracts()
	for _, t := range k.seen {
		if k.impl[t] == nil {
			return fmt.Errorf("%v has no implementation: use app.Bind[%v](...)", t, t)
		}
	}
	return nil
}

func (a *Core[S]) Add[C any, A AnyApp, I, O any, L failures](cmd func(C, *AppCtx[A, I]) (O, Result[L])) *S {
	n := a.open().child()
	if n.parentIsCommand("a command was added to") {
		return spawn[S](n)
	}
	k, t := n.core.contracts(), reflect.TypeFor[C]()
	at := n.core.caller()
	key, name, err := method[C](cmd)
	if err != nil {
		n.fail("%s: %v", at, err)
	}
	n.cmd = newCommand(n, func(x *AppCtx[A, I]) (O, error) {
		impl, ok := k.impl[t].(C)
		if !ok {
			var zero O
			return zero, fmt.Errorf("%v has no implementation", t)
		}
		// Not "return cmd(impl, x)": Go 1.27.4 converts the error wrongly there, and
		// errors.Is, errors.As and == can then miss it. The tests cover this.
		out, err := cmd(impl, x)
		return out, err
	})
	n.cmd.fn, n.cmd.method = nil, false // Call doesn't use it
	n.cmd.Name = name
	var errs L
	for _, f := range errs.failures() {
		n.cmd.addError(n.declare(f))
	}
	n.core.nodes = append(n.core.nodes, n)
	k.see(t)
	k.added[key] = append(k.added[key], n.cmd)
	return spawn[S](n)
}

// Command returns a command that was already added here or below, for example by an
// extension, to connect it to channels.
func (a *Core[S]) Command[C any, A AnyApp, I, O any, L failures](cmd func(C, *AppCtx[A, I]) (O, Result[L])) *S {
	n := a.open()
	at := n.core.caller()
	key, name, err := method[C](cmd)
	var here []*Command
	for _, c := range n.core.contracts().added[key] {
		if c.node.below(n) {
			here = append(here, c)
		}
	}
	switch {
	case err != nil:
		n.fail("%s: %v", at, err)
	case len(here) == 0:
		n.fail("%s: %s isn't added here yet: use Add", at, name)
	case len(here) > 1:
		n.fail("%s: %s is added here %d times: use Command on the App of one", at, name, len(here))
	default:
		return spawn[S](here[0].node)
	}
	lost := n.child() // the chain can go on, but Build fails
	lost.cmd = &Command{node: lost}
	return spawn[S](lost)
}

// Call runs a command from Go, with its rules and validation.
func (a *Core[S]) Call[C any, A AnyApp, I, O any, L failures](ctx context.Context, cmd func(C, *AppCtx[A, I]) (O, Result[L]), in I) (out O, err error) {
	if err := a.made().core.usable(); err != nil {
		return out, err
	}
	key, _, err := method[C](cmd)
	if err != nil {
		return out, err
	}
	var here []*Command
	for _, c := range a.node.core.contracts().added[key] {
		if c.node.below(a.node) {
			here = append(here, c)
		}
	}
	if len(here) != 1 {
		return out, fmt.Errorf("gowuwu: %s is added here %d times", key, len(here))
	}
	return direct[I, O](ctx, here[0], in)
}
