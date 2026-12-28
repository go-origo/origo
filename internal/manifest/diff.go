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
// Inputs also count where a channel reads them (a field moved from the body to
// the query, or to another gRPC field number, breaks clients) and which headers,
// cookies and flags are required. A header or cookie no longer read is
// compatible, since clients may keep sending it; a flag is not, since the CLI
// rejects unknown flags. The alternatives of a oneOf, such as the [T, null] of a
// core.Sometimes[*T], are compared one by one, so a change inside T keeps its
// kind. A renamed $def, recursive or not, is no change.
//
// Source positions, ordering, summaries, descriptions and the direct Call view
// (a compile-time contract) are ignored, and so are declared errors,
// response headers and statuses, and mounts, which Diff does not compare yet. A raw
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
		if c == nil {
			continue
		}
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
		d.locations(oi, ci)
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
	find := func(list []Outside, o Outside) (Outside, bool) {
		for _, x := range list {
			// Header names are case-insensitive, as core reads them.
			if x.Kind == o.Kind && (x.Name == o.Name || o.Kind == "header" && strings.EqualFold(x.Name, o.Name)) {
				return x, true
			}
		}
		return Outside{}, false
	}
	for _, o := range was {
		if _, ok := find(now, o); ok {
			continue
		}
		if o.Kind == "flag" {
			d.change(Breaking, "input", "no longer reads flag %q: clients that pass it are rejected", o.Name)
		} else {
			d.change(Compatible, "input", "no longer reads %s %q", o.Kind, o.Name)
		}
	}
	for _, o := range now {
		old, ok := find(was, o)
		switch {
		case !ok && o.Required:
			d.change(Breaking, "input", "new required %s %q", o.Kind, o.Name)
		case !ok:
			d.change(Compatible, "input", "now also reads %s %q", o.Kind, o.Name)
		case o.Required && !old.Required:
			d.change(Breaking, "input", "%s %q is now required", o.Kind, o.Name)
		}
	}
}

// locations reports the fields a channel now reads from another place, such as
// the query instead of the body, or another gRPC field number.
func (d *differ) locations(oi, ci *Input) {
	if oi == nil || ci == nil || oi.Schema == nil || ci.Schema == nil {
		return
	}
	o, ok1 := resolve(d.old, oi.Schema)
	c, ok2 := resolve(d.cur, ci.Schema)
	if !ok1 || !ok2 || o == nil || c == nil {
		return
	}
	for _, name := range slices.Sorted(maps.Keys(c.Properties)) {
		if _, had := o.Properties[name]; !had {
			continue
		}
		was, now := oi.Locations[name], ci.Locations[name]
		if outsideKind(was) && outsideKind(now) {
			continue // a renamed header, cookie or flag: outside reports it
		}
		if was != now {
			d.change(Breaking, "input."+name, "read from %s instead of %s", cmp.Or(now, "the default place"), cmp.Or(was, "the default place"))
		}
	}
}

// visiting holds the pairs of $ref, old and new, being compared on the current
// path: a recursive type stops there, whatever its name on each side.
type visiting map[[2]string]bool

// resolve follows $ref through the manifest's own $defs. It reports false for a
// $ref to a missing or a non-local $def, or a cycle of $refs alone.
func resolve(m *Manifest, s *Schema) (*Schema, bool) {
	hops := map[string]bool{}
	for s != nil && s.Ref != "" {
		name, ok := strings.CutPrefix(s.Ref, "#/$defs/")
		if !ok || hops[s.Ref] {
			return nil, false
		}
		hops[s.Ref] = true
		if s = m.Defs[name]; s == nil {
			return nil, false
		}
	}
	return s, true
}

// pair resolves both sides; it reports false when the comparison stops here.
func (d *differ) pair(path string, os, cs *Schema, seen visiting) (*Schema, *Schema, visiting, bool) {
	if seen == nil {
		seen = visiting{}
	}
	if os == nil || cs == nil {
		if os != cs {
			d.change(Unsupported, path, "a schema is null on one side")
		}
		return nil, nil, nil, false
	}
	if os.Ref != "" || cs.Ref != "" {
		key := [2]string{os.Ref, cs.Ref}
		if seen[key] {
			return nil, nil, nil, false // a recursive type already being compared
		}
		seen[key] = true
	}
	o, ok1 := resolve(d.old, os)
	c, ok2 := resolve(d.cur, cs)
	switch {
	case !ok1:
		d.change(Unsupported, path, "the baseline's %s names no $def", os.Ref)
		return nil, nil, nil, false
	case !ok2:
		d.change(Unsupported, path, "%s names no $def", cs.Ref)
		return nil, nil, nil, false
	}
	return o, c, seen, true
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
func (d *differ) input(path string, os, cs *Schema, seen visiting) {
	switch {
	case os == nil && cs == nil:
		return
	case os == nil:
		os = &Schema{Type: "object"}
	case cs == nil:
		cs = &Schema{Type: "object"}
	}
	o, c, seen, ok := d.pair(path, os, cs, seen)
	if !ok || d.oneOf(path, o, c, seen, d.input) || !d.shape(path, o, c, true) {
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
			d.input(p, op, c.Properties[name], maps.Clone(seen))
		}
	}
	d.children(path, o, c, seen, d.input)
}

// output compares what clients read: a field that is gone breaks them, a new
// one does not.
func (d *differ) output(path string, os, cs *Schema, seen visiting) {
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
	if !ok || d.oneOf(path, o, c, seen, d.output) || !d.shape(path, o, c, false) {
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
			d.output(p, o.Properties[name], cp, maps.Clone(seen))
		}
	}
	for _, name := range slices.Sorted(maps.Keys(c.Properties)) {
		if _, ok := o.Properties[name]; !ok {
			d.change(Compatible, path+"."+name, "added")
		}
	}
	d.children(path, o, c, seen, d.output)
}

func (d *differ) children(path string, o, c *Schema, seen visiting, next func(string, *Schema, *Schema, visiting)) {
	if o.Items != nil || c.Items != nil {
		if o.Items == nil || c.Items == nil {
			d.change(Unsupported, path+"[]", "items changed")
		} else {
			next(path+"[]", o.Items, c.Items, maps.Clone(seen))
		}
	}
	if o.AdditionalProperties != nil || c.AdditionalProperties != nil {
		if o.AdditionalProperties == nil || c.AdditionalProperties == nil {
			d.change(Unsupported, path+"{}", "additionalProperties changed")
		} else {
			next(path+"{}", o.AdditionalProperties, c.AdditionalProperties, maps.Clone(seen))
		}
	}
}

func (d *differ) events() {
	old := map[string]*Event{}
	for _, e := range d.old.Events {
		if e != nil && e.Subscribe != "" {
			old[e.Name] = e
		}
	}
	for _, e := range d.cur.Events {
		if e == nil || e.Subscribe == "" {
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

// oneOf compares the alternatives of a oneOf, such as the [T, null] of a
// core.Sometimes[*T]: one by one when both sides list the same kinds in the same
// order, so changes inside T keep their kind. It reports whether either side
// has a oneOf, which ends the comparison of the schema itself.
func (d *differ) oneOf(path string, o, c *Schema, seen visiting, next func(string, *Schema, *Schema, visiting)) bool {
	if len(o.OneOf) == 0 && len(c.OneOf) == 0 {
		return false
	}
	same := len(o.OneOf) == len(c.OneOf) && !slices.Contains(o.OneOf, nil) && !slices.Contains(c.OneOf, nil)
	for i := 0; same && i < len(o.OneOf); i++ {
		same = (o.OneOf[i].Type == "null") == (c.OneOf[i].Type == "null")
	}
	if !same {
		d.change(Unsupported, path, "oneOf changed from %d to %d alternatives", len(o.OneOf), len(c.OneOf))
		return true
	}
	for i := range o.OneOf {
		next(path, o.OneOf[i], c.OneOf[i], maps.Clone(seen))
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

func outsideKind(location string) bool {
	kind, _, _ := strings.Cut(location, "=")
	return kind == "header" || kind == "cookie" || kind == "flag"
}
