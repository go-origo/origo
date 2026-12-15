package manifest

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"strings"
)

// Kind classifies a Change.
type Kind string

const (
	// Breaking changes can make a client of the baseline fail: a removed binding,
	// a newly required input, an input or output field removed.
	Breaking Kind = "breaking"
	// Unsupported changes are ones Diff does not classify, such as a changed
	// type or enum: a person has to decide whether clients still work.
	Unsupported Kind = "unsupported"
	// Compatible changes keep every client of the baseline working, such as a new
	// binding or optional input.
	Compatible Kind = "compatible"
)

// Change is one difference between two manifests.
type Change struct {
	Kind Kind `json:"kind"`
	// Channel and Binding name where the change is seen, such as "http" and
	// "POST /todos"; both are empty for a change of the whole manifest, and
	// Channel is "event" for an event.
	Channel string `json:"channel,omitzero"`
	Binding string `json:"binding,omitzero"`
	// Path is the field the change is about, such as "input.items[].name".
	Path    string `json:"path,omitzero"`
	Message string `json:"message"`
}

// String is the change as diff prints it.
func (c Change) String() string {
	var b strings.Builder
	if c.Channel != "" {
		fmt.Fprintf(&b, "%s %s: ", c.Channel, c.Binding)
	}
	if c.Path != "" {
		b.WriteString(c.Path)
		b.WriteString(": ")
	}
	b.WriteString(c.Message)
	return b.String()
}

// Report is what Diff finds, in a stable order: by channel, binding, path and
// message.
type Report struct {
	Changes []Change `json:"changes"`
}

// Has reports whether the report holds a change of kind k.
func (r Report) Has(k Kind) bool {
	return slices.ContainsFunc(r.Changes, func(c Change) bool { return c.Kind == k })
}

// Diff compares the contract of manifest cur with the baseline old, as clients
// of old see it: each binding of each channel, by its method and address (so
// renaming a function changes nothing), with its input and output schemas, and
// the events clients can subscribe to.
//
// Source positions, ordering, summaries, descriptions and the direct Call view
// (a compile-time contract) are ignored, and so are declared errors and
// response headers and statuses, which Diff does not compare yet. A raw
// handler counts only by its binding, since it describes nothing else. A schedule
// change is compatible: no client calls it.
func Diff(old, cur *Manifest) Report {
	d := &differ{old: old, cur: cur}
	if old.SchemaVersion != cur.SchemaVersion {
		d.add(Change{Kind: Unsupported, Message: fmt.Sprintf("schemaVersion %d and %d cannot be compared", old.SchemaVersion, cur.SchemaVersion)})
		return d.report()
	}
	oldB, curB := bindings(old), bindings(cur)
	for _, k := range slices.SortedFunc(maps.Keys(oldB), compareKeys) {
		oc := oldB[k]
		cc, ok := curB[k]
		d.at(k)
		if !ok {
			if k.channel == "cron" {
				d.change(Compatible, "", "schedule removed")
			} else {
				d.change(Breaking, "", "removed")
			}
			continue
		}
		d.command(k.channel, oc, cc)
	}
	for _, k := range slices.SortedFunc(maps.Keys(curB), compareKeys) {
		if _, ok := oldB[k]; !ok {
			d.at(k)
			if k.channel == "cron" {
				d.change(Compatible, "", "schedule added")
			} else {
				d.change(Compatible, "", "added")
			}
		}
	}
	d.events()
	return d.report()
}

type bindingKey struct{ channel, binding string }

func compareKeys(a, b bindingKey) int {
	return cmp.Or(strings.Compare(a.channel, b.channel), strings.Compare(a.binding, b.binding))
}

func bindings(m *Manifest) map[bindingKey]*Command {
	out := map[bindingKey]*Command{}
	for _, c := range m.Commands {
		for ch, b := range c.Bindings {
			out[bindingKey{ch, b.String()}] = c
		}
	}
	return out
}

type differ struct {
	old, cur *Manifest
	key      bindingKey
	changes  []Change
}

func (d *differ) at(k bindingKey) { d.key = k }

func (d *differ) add(c Change) { d.changes = append(d.changes, c) }

func (d *differ) change(k Kind, path, format string, args ...any) {
	d.add(Change{Kind: k, Channel: d.key.channel, Binding: d.key.binding, Path: path, Message: fmt.Sprintf(format, args...)})
}

func (d *differ) report() Report {
	slices.SortStableFunc(d.changes, func(a, b Change) int {
		return cmp.Or(
			strings.Compare(a.Channel, b.Channel), strings.Compare(a.Binding, b.Binding),
			strings.Compare(a.Path, b.Path), strings.Compare(a.Message, b.Message))
	})
	return Report{Changes: slices.Clip(d.changes)}
}

func (d *differ) command(ch string, oc, cc *Command) {
	if ch == "cron" {
		return // nothing calls a schedule: its inputs are the command's own business
	}
	if oc.Stream != cc.Stream {
		d.change(Breaking, "", "stream changed from %t to %t", oc.Stream, cc.Stream)
		return
	}
	if oc.Raw != cc.Raw {
		d.change(Unsupported, "", "raw handler changed from %t to %t", oc.Raw, cc.Raw)
		return
	}
	if oc.Raw {
		return // a raw handler describes no inputs or outputs: only its binding counts
	}
	oi, ci := oc.Inputs[ch], cc.Inputs[ch]
	if oi != nil || ci != nil {
		var os, cs *Schema
		if oi != nil {
			os = oi.Schema
		}
		if ci != nil {
			cs = ci.Schema
		}
		d.input("input", os, cs, nil)
		d.outside(oi, ci)
	}
	var oo, co *Schema
	if oc.Output != nil {
		oo = oc.Output.Schema
	}
	if cc.Output != nil {
		co = cc.Output.Schema
	}
	d.output("output", oo, co, nil)
}

func (d *differ) outside(oi, ci *Input) {
	var was, now []Outside
	if oi != nil {
		was = oi.Outside
	}
	if ci != nil {
		now = ci.Outside
	}
	for _, o := range was {
		if !slices.Contains(now, o) {
			d.change(Breaking, "input", "no longer reads %s %q", o.Kind, o.Name)
		}
	}
	for _, o := range now {
		if !slices.Contains(was, o) {
			d.change(Compatible, "input", "now also reads %s %q", o.Kind, o.Name)
		}
	}
}

// resolve follows $ref through the manifest's own $defs; seen stops a cycle.
func resolve(m *Manifest, s *Schema, seen map[string]bool) (*Schema, bool) {
	for s != nil && s.Ref != "" {
		name, ok := strings.CutPrefix(s.Ref, "#/$defs/")
		if !ok || seen[s.Ref] {
			return s, false
		}
		seen[s.Ref] = true
		s = m.Defs[name]
	}
	return s, true
}

// pair resolves both sides; it reports false when the comparison stops here.
func (d *differ) pair(path string, os, cs *Schema, seen []map[string]bool) (*Schema, *Schema, []map[string]bool, bool) {
	if seen == nil {
		seen = []map[string]bool{{}, {}}
	}
	if os != nil && cs != nil && os.Ref != "" && os.Ref == cs.Ref && seen[0][os.Ref] && seen[1][cs.Ref] {
		return nil, nil, nil, false // a recursive type already being compared
	}
	o, ok1 := resolve(d.old, os, seen[0])
	c, ok2 := resolve(d.cur, cs, seen[1])
	if !ok1 || !ok2 {
		if !ok1 && !ok2 && os.Ref == cs.Ref {
			return nil, nil, nil, false
		}
		d.change(Unsupported, path, "a $ref this origo cannot resolve")
		return nil, nil, nil, false
	}
	return o, c, seen, true
}

func cloneSeen(seen []map[string]bool) []map[string]bool {
	return []map[string]bool{maps.Clone(seen[0]), maps.Clone(seen[1])}
}

// shape reports the changes of a schema that are neither properties nor items:
// type, enum, oneOf and constraints. input says which side clients write.
func (d *differ) shape(path string, o, c *Schema, input bool) bool {
	if o.Type != c.Type {
		d.change(Unsupported, path, "type changed from %s to %s", typeName(o), typeName(c))
		return false
	}
	if !slices.Equal(sorted(o.Enum), sorted(c.Enum)) {
		removed := len(o.Enum) == 0 || slices.ContainsFunc(o.Enum, func(v string) bool { return !slices.Contains(c.Enum, v) })
		added := len(c.Enum) == 0 || slices.ContainsFunc(c.Enum, func(v string) bool { return !slices.Contains(o.Enum, v) })
		switch {
		case input && removed, !input && added:
			d.change(Unsupported, path, "enum changed from %v to %v", o.Enum, c.Enum)
		default:
			d.change(Compatible, path, "enum changed from %v to %v", o.Enum, c.Enum)
		}
	}
	if len(o.OneOf) > 0 || len(c.OneOf) > 0 {
		if !equalSchemas(d, o.OneOf, c.OneOf) {
			d.change(Unsupported, path, "oneOf changed")
		}
		return false
	}
	if constraints(o) != constraints(c) {
		d.change(Unsupported, path, "constraints changed from %s to %s", constraints(o), constraints(c))
	}
	if (o.Format != c.Format) || (o.ContentMediaType != c.ContentMediaType) || (o.ContentEncoding != c.ContentEncoding) {
		d.change(Unsupported, path, "format changed from %q to %q", o.Format+o.ContentMediaType+o.ContentEncoding, c.Format+c.ContentMediaType+c.ContentEncoding)
	}
	return true
}

// input compares what clients send: a field they may not send any more, or
// one they must send now, breaks them, since origo rejects unknown fields.
func (d *differ) input(path string, os, cs *Schema, seen []map[string]bool) {
	switch {
	case os == nil && cs == nil:
		return
	case os == nil:
		os = &Schema{Type: "object"}
	case cs == nil:
		cs = &Schema{Type: "object"}
	}
	o, c, seen, ok := d.pair(path, os, cs, seen)
	if !ok || !d.shape(path, o, c, true) {
		return
	}
	for _, name := range slices.Sorted(maps.Keys(o.Properties)) {
		if _, ok := c.Properties[name]; !ok {
			d.change(Breaking, path+"."+name, "removed: clients that send it are rejected")
		}
	}
	for _, name := range slices.Sorted(maps.Keys(c.Properties)) {
		p := path + "." + name
		req := slices.Contains(c.Required, name)
		op, had := o.Properties[name]
		switch {
		case !had && req:
			d.change(Breaking, p, "new required input")
		case !had:
			d.change(Compatible, p, "new optional input")
		default:
			if req && !slices.Contains(o.Required, name) {
				d.change(Breaking, p, "now required")
			} else if !req && slices.Contains(o.Required, name) {
				d.change(Compatible, p, "now optional")
			}
			d.input(p, op, c.Properties[name], cloneSeen(seen))
		}
	}
	d.children(path, o, c, seen, d.input)
}

// output compares what clients read: a field that is gone breaks them, a new
// one does not.
func (d *differ) output(path string, os, cs *Schema, seen []map[string]bool) {
	switch {
	case os == nil && cs == nil:
		return
	case os == nil:
		d.change(Compatible, path, "now returns a result")
		return
	case cs == nil:
		d.change(Breaking, path, "no longer returns a result")
		return
	}
	o, c, seen, ok := d.pair(path, os, cs, seen)
	if !ok || !d.shape(path, o, c, false) {
		return
	}
	for _, name := range slices.Sorted(maps.Keys(o.Properties)) {
		p := path + "." + name
		cp, ok := c.Properties[name]
		switch {
		case !ok:
			d.change(Breaking, p, "removed")
		default:
			if slices.Contains(o.Required, name) && !slices.Contains(c.Required, name) {
				d.change(Breaking, p, "may now be absent")
			}
			d.output(p, o.Properties[name], cp, cloneSeen(seen))
		}
	}
	for _, name := range slices.Sorted(maps.Keys(c.Properties)) {
		if _, ok := o.Properties[name]; !ok {
			d.change(Compatible, path+"."+name, "added")
		}
	}
	d.children(path, o, c, seen, d.output)
}

func (d *differ) children(path string, o, c *Schema, seen []map[string]bool, next func(string, *Schema, *Schema, []map[string]bool)) {
	if o.Items != nil || c.Items != nil {
		if o.Items == nil || c.Items == nil {
			d.change(Unsupported, path+"[]", "items changed")
		} else {
			next(path+"[]", o.Items, c.Items, cloneSeen(seen))
		}
	}
	if o.AdditionalProperties != nil || c.AdditionalProperties != nil {
		if o.AdditionalProperties == nil || c.AdditionalProperties == nil {
			d.change(Unsupported, path+"{}", "additionalProperties changed")
		} else {
			next(path+"{}", o.AdditionalProperties, c.AdditionalProperties, cloneSeen(seen))
		}
	}
}

func (d *differ) events() {
	old := map[string]*Event{}
	for _, e := range d.old.Events {
		if e.Subscribe != "" {
			old[e.Name] = e
		}
	}
	for _, e := range d.cur.Events {
		if e.Subscribe == "" {
			continue
		}
		d.key = bindingKey{"event", e.Name}
		o, ok := old[e.Name]
		if !ok {
			d.change(Compatible, "", "added")
			continue
		}
		delete(old, e.Name)
		if o.Keyed != e.Keyed {
			d.change(Breaking, "", "keyed changed from %t to %t", o.Keyed, e.Keyed)
		}
		d.output("payload", o.Payload, e.Payload, nil)
	}
	for _, name := range slices.Sorted(maps.Keys(old)) {
		d.key = bindingKey{"event", name}
		d.change(Breaking, "", "removed")
	}
}

func equalSchemas(d *differ, a, b []*Schema) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		probe := &differ{old: d.old, cur: d.cur}
		probe.output("", a[i], b[i], nil)
		probe.input("", a[i], b[i], nil)
		if len(probe.changes) > 0 {
			return false
		}
	}
	return true
}

func typeName(s *Schema) string { return cmp.Or(s.Type, "any") }

func sorted(v []string) []string { return slices.Sorted(slices.Values(v)) }

func constraints(s *Schema) string {
	var parts []string
	f := func(name string, v *float64) {
		if v != nil {
			parts = append(parts, fmt.Sprintf("%s=%g", name, *v))
		}
	}
	n := func(name string, v *int) {
		if v != nil {
			parts = append(parts, fmt.Sprintf("%s=%d", name, *v))
		}
	}
	f("minimum", s.Minimum)
	f("maximum", s.Maximum)
	f("exclusiveMinimum", s.ExclusiveMinimum)
	f("exclusiveMaximum", s.ExclusiveMaximum)
	f("multipleOf", s.MultipleOf)
	n("minLength", s.MinLength)
	n("maxLength", s.MaxLength)
	n("minItems", s.MinItems)
	n("maxItems", s.MaxItems)
	if s.Pattern != "" {
		parts = append(parts, "pattern="+s.Pattern)
	}
	if s.UniqueItems {
		parts = append(parts, "uniqueItems")
	}
	if len(parts) == 0 {
		return "none"
	}
	return strings.Join(parts, ",")
}
