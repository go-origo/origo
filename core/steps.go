package core

import (
	"cmp"
	"maps"
	"reflect"
	"slices"
)

// StepKind is what a Step of a view's pipeline is.
type StepKind string

// Step kinds.
const (
	StepBefore   StepKind = "before"   // Before
	StepWith     StepKind = "with"     // With, WithHTTP, WithCLI, ...
	StepTimeout  StepKind = "timeout"  // Timeout; Func is the duration
	StepResolver StepKind = "resolver" // a Resolver or Decorate the view's ext fields use
)

// Step is one piece of what runs around a command on a view, for tools that
// show it, such as route:show. It is metadata read at build time: changing a
// Step changes nothing that runs.
type Step struct {
	Kind StepKind
	// Func names the Go function, as Info.Func does; empty for a function
	// literal and for Decorate. A Timeout's is its duration.
	Func string
	// At is where it was registered.
	At string
	// Channel is the channel a WithHTTP, WithCLI, ... targets; empty for
	// every channel and Call.
	Channel string
	// Ext and Type are the ext name and the type a resolver gives.
	Ext  string
	Type string
}

// Steps returns what runs around the command on this view: its Before hooks
// and middleware in the order they wrap it, then the resolvers its ext fields
// use, by ext name.
func (v View) Steps() []Step {
	var out []Step
	add := func(mw *middleware) {
		out = append(out, Step{Kind: mw.kind, Func: mw.fn, At: mw.at, Channel: mw.channel})
	}
	for i := range len(v.mws) + 1 {
		if i < len(v.befores) {
			for _, b := range v.befores[i] {
				add(b)
			}
		}
		if i < len(v.mws) {
			add(v.mws[i])
		}
	}
	rs := slices.Collect(maps.Keys(v.slots))
	slices.SortFunc(rs, func(a, b *resolver) int {
		return cmp.Or(cmp.Compare(a.key.ext, b.key.ext), cmp.Compare(typeID(a.key.t), typeID(b.key.t)), cmp.Compare(a.at, b.at))
	})
	for _, r := range rs {
		out = append(out, Step{Kind: StepResolver, Func: r.fn, At: r.at, Ext: r.key.ext, Type: r.key.t.String()})
	}
	return out
}

// typeID is t's name with its package path: String alone shows model.User for
// both billing/model.User and auth/model.User, and the order must not depend
// on map iteration.
func typeID(t reflect.Type) string {
	if t.Name() != "" {
		return t.PkgPath() + "." + t.Name()
	}
	if t.Kind() == reflect.Pointer && t.Elem().Name() != "" {
		return "*" + typeID(t.Elem())
	}
	return t.String()
}
