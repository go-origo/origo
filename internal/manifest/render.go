package manifest

import (
	"cmp"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"text/tabwriter"

	"github.com/go-origo/origo/internal/channel"
	"github.com/go-origo/origo/internal/term"
)

// Filter keeps the commands bound to ch, with only that binding, input and errors,
// and the mounts when ch is http, and leaves m unchanged. An empty ch keeps every command.
func (m *Manifest) Filter(ch string) *Manifest {
	if ch == "" {
		return m
	}
	out := *m
	out.Commands = nil
	if ch != "http" {
		out.Mounts = nil
	}
	for _, c := range m.Commands {
		b, ok := c.Bindings[ch]
		if !ok {
			continue
		}
		cc := *c
		cc.Bindings = map[string]Binding{ch: b}
		cc.Inputs, cc.Errors = nil, nil
		if in, ok := c.Inputs[ch]; ok {
			cc.Inputs = map[string]*Input{ch: in}
		}
		if errs, ok := c.Errors[ch]; ok {
			cc.Errors = map[string][]*Error{ch: errs}
		}
		out.Commands = append(out.Commands, &cc)
	}
	return &out
}

// KnownChannel reports whether ch names a channel a command can be bound to.
func KnownChannel(ch string) bool { return slices.Contains(channel.Names, ch) }

// WriteList writes one row per binding: the command, the channel and the address.
// The mounts, with the module that added them, come last.
func WriteList(w io.Writer, m *Manifest) error {
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	_, _ = fmt.Fprintln(tw, "COMMAND\tCHANNEL\tBINDING\tAT")
	for _, c := range m.Commands {
		id := term.Sanitize(ShortID(c))
		if c.Stream {
			id += " (stream)"
		}
		chs := bindingOrder(c)
		if len(chs) == 0 {
			_, _ = fmt.Fprintf(tw, "%s\t-\t-\t%s\n", id, term.Sanitize(c.At))
			continue
		}
		for i, ch := range chs {
			name, at := id, term.Sanitize(c.At)
			if i > 0 {
				name, at = "", ""
			}
			_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", name, ch, term.Sanitize(c.Bindings[ch].String()), at)
		}
	}
	for _, mt := range m.Mounts {
		name := "mount"
		if mt.Module != "" {
			name += " (" + mt.Module + ")"
		}
		_, _ = fmt.Fprintf(tw, "%s\thttp\t%s\t-\n", term.Sanitize(name), term.Sanitize(mt.Path))
	}
	return tw.Flush()
}

// WriteShow writes everything the manifest knows about c, limited to channel ch
// when it is not empty.
func WriteShow(w io.Writer, m *Manifest, c *Command, ch string) error {
	p := func(format string, args ...any) { _, _ = fmt.Fprintf(w, format, args...) }
	p("%s\n", term.Sanitize(ShortID(c)))
	if c.Func != "" {
		p("  func:     %s\n", term.Sanitize(c.Func))
	}
	p("  at:       %s\n", term.Sanitize(c.At))
	if c.Summary != "" {
		p("  summary:  %s\n", term.Sanitize(c.Summary))
	}
	if c.Stream {
		p("  stream:   yes\n")
	}
	if len(c.Listens) > 0 {
		p("  listens:  %s\n", term.Sanitize(strings.Join(c.Listens, ", ")))
	}
	p("  bindings:\n")
	for _, name := range bindingOrder(c) {
		if ch == "" || ch == name {
			p("    %-5s %s\n", name, term.Sanitize(c.Bindings[name].String()))
		}
	}
	// Channels that see the same input and errors share one section.
	var order []string
	groups := map[string][]string{}
	for _, name := range slices.Sorted(maps.Keys(c.Inputs)) {
		if ch != "" && name != ch {
			continue
		}
		body := viewBody(c.Inputs[name], c.Errors[name])
		if groups[body] == nil {
			order = append(order, body)
		}
		groups[body] = append(groups[body], name)
	}
	for _, body := range order {
		p("  view (%s):\n%s", strings.Join(groups[body], ", "), body)
	}
	if c.Output != nil && c.Output.Schema != nil {
		p("  output:   %s\n", describe(c.Output.Schema))
	}
	return nil
}

// viewBody renders what one channel accepts and reports.
func viewBody(in *Input, errs []*Error) string {
	var b strings.Builder
	props := slices.Sorted(maps.Keys(in.Schema.Properties))
	if len(props) == 0 && len(in.Outside) == 0 {
		b.WriteString("    input: none\n")
	}
	for _, prop := range props {
		req := ""
		if slices.Contains(in.Schema.Required, prop) {
			req = " (required)"
		}
		fmt.Fprintf(&b, "    %s: %s%s\n", term.Sanitize(prop), describe(in.Schema.Properties[prop]), req)
	}
	for _, o := range in.Outside {
		fmt.Fprintf(&b, "    %s %s\n", term.Sanitize(o.Kind), term.Sanitize(o.Name))
	}
	for _, e := range errs {
		fmt.Fprintf(&b, "    error: %s %s\n", term.Sanitize(e.Category), term.Sanitize(e.Code))
	}
	for _, s := range in.Steps {
		name := cmp.Or(s.Func, "func literal")
		switch s.Kind {
		case "timeout":
			name = s.Func
		case "resolver":
			name = "ext:" + s.Ext + " " + s.Type
			if s.Func != "" {
				name += " from " + s.Func
			}
		}
		if s.Channel != "" {
			name += " (" + s.Channel + " only)"
		}
		fmt.Fprintf(&b, "    %-9s %s  %s\n", term.Sanitize(s.Kind)+":", term.Sanitize(shortFunc(name)), term.Sanitize(s.At))
	}
	return b.String()
}

// shortFunc drops the package directories of the function names in s.
func shortFunc(s string) string {
	fields := strings.Fields(s)
	for i, f := range fields {
		if j := strings.LastIndex(f, "/"); j >= 0 && !strings.HasPrefix(f, "(") {
			fields[i] = f[j+1:]
		}
	}
	return strings.Join(fields, " ")
}

// ShortID is c's ID for display: an ID made from the function drops the package
// directory, such as "todos.Service.Create#2" for
// "example.com/app/todos.Service.Create#2". An ID made from a binding, such as a
// cron schedule or a gRPC method, is shown whole.
func ShortID(c *Command) string {
	if c.Func == "" || !strings.HasPrefix(c.ID, c.Func) {
		return c.ID
	}
	return c.ID[strings.LastIndex(c.Func, "/")+1:]
}

// bindingOrder lists c's channels in the order of channel.Names.
func bindingOrder(c *Command) []string {
	var out []string
	for _, ch := range channel.Names {
		if _, ok := c.Bindings[ch]; ok {
			out = append(out, ch)
		}
	}
	return out
}

// describe is a one-line summary of a schema, such as "string" or "Todo".
func describe(s *Schema) string {
	switch {
	case s == nil:
		return "-"
	case s.Ref != "":
		return term.Sanitize(s.Ref[strings.LastIndex(s.Ref, "/")+1:])
	case s.Type == "array" && s.Items != nil:
		return "[]" + describe(s.Items)
	case len(s.OneOf) > 0:
		parts := make([]string, len(s.OneOf))
		for i, o := range s.OneOf {
			parts[i] = describe(o)
		}
		return strings.Join(parts, " | ")
	case s.Format != "":
		return term.Sanitize(s.Type + " (" + s.Format + ")")
	case s.Type != "":
		return term.Sanitize(s.Type)
	}
	return "any"
}

// WriteEvents writes one row per event: whether it is keyed, the command that
// authorizes a subscription ("-" for an event clients cannot subscribe to) and
// the commands that listen to it.
func WriteEvents(w io.Writer, m *Manifest) error {
	if len(m.Events) == 0 {
		_, err := fmt.Fprintln(w, "no events")
		return err
	}
	short := func(id string) string {
		for _, c := range m.Commands {
			if c.ID == id {
				return term.Sanitize(ShortID(c))
			}
		}
		return term.Sanitize(id)
	}
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	_, _ = fmt.Fprintln(tw, "EVENT\tKEYED\tSUBSCRIBE\tLISTENERS")
	for _, e := range m.Events {
		keyed, sub := "no", "-"
		if e.Keyed {
			keyed = "yes"
		}
		if e.Subscribe != "" {
			sub = short(e.Subscribe)
		}
		listeners := make([]string, len(e.Listeners))
		for i, id := range e.Listeners {
			listeners[i] = short(id)
		}
		_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", term.Sanitize(e.Name), keyed, sub, cmp.Or(strings.Join(listeners, ", "), "-"))
	}
	return tw.Flush()
}
