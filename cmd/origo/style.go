package main

import (
	"flag"
	"fmt"
	"io"
	"strconv"
	"strings"
	"text/tabwriter"

	"github.com/go-origo/origo/cli"
	"github.com/go-origo/origo/internal/check"
	"github.com/go-origo/origo/internal/scaffold"
	"github.com/go-origo/origo/internal/term"
)

// style paints origo's own output with the adaptive color scheme of an app's CLI
// help. The zero style paints nothing, so output that is not a color terminal
// (a pipe, a file, NO_COLOR, TERM=dumb) stays byte for byte the plain text.
type style struct {
	on                                       bool
	title, subtitle, command, flag, flagType string
	required, muted, border, ok              string
}

// styleFor returns the style for output written to w.
func styleFor(w io.Writer) style {
	if !term.ColorEnabled(w) || !enableVT(w) {
		return style{}
	}
	return colorStyle(term.IsDarkBackground())
}

// colorStyle returns the colors of cli.DefaultColorScheme for a dark or light
// background, plus a green for success that the help has no use for.
func colorStyle(dark bool) style {
	ld := func(light, darkC cli.Color) cli.Color {
		if dark {
			return darkC
		}
		return light
	}
	cs := cli.DefaultColorScheme(ld)
	code := func(c cli.Color) string { return term.ColorCode(string(c)) }
	return style{
		on:       true,
		title:    code(cs.Title),
		subtitle: code(cs.Subtitle),
		command:  code(cs.Command),
		flag:     code(cs.Flag),
		flagType: code(cs.FlagType),
		required: code(cs.Required),
		muted:    code(cs.Muted),
		border:   code(cs.Border),
		ok:       code(ld("28", "42")),
	}
}

func (s style) paint(code, text string) string { return term.Paint(s.on, code, text) }

func (s style) bold(code, text string) string { return term.Paint(s.on, term.Bold+code, text) }

// writeUsage writes a command's usage text and, when fs is not nil, its flags:
// as they are without color, or styled like an app's CLI help.
func writeUsage(w io.Writer, text string, fs *flag.FlagSet) {
	s := styleFor(w)
	if !s.on {
		_, _ = io.WriteString(w, text)
		if fs != nil {
			fs.SetOutput(w)
			fs.PrintDefaults()
		}
		return
	}
	_, _ = io.WriteString(w, s.usage(text))
	if fs != nil {
		_, _ = io.WriteString(w, s.flags(fs))
	}
}

// writeMainUsage writes origo's own help, under a box like an app's CLI help.
func writeMainUsage(w io.Writer) {
	s := styleFor(w)
	if !s.on {
		_, _ = io.WriteString(w, usage)
		return
	}
	_, _ = io.WriteString(w, s.header())
	_, _ = io.WriteString(w, s.usage(usage))
}

func (s style) header() string {
	title := s.bold(s.subtitle, "◎") + " " + s.bold(s.title, "origo") + " " + s.paint(s.subtitle, "CLI") +
		"  " + s.paint(s.muted, term.Sanitize(version()))
	return term.BoxWithBorder([][]string{{title}}, true, s.border) + "\n"
}

// usage styles a usage text: the usage line, headings (unindented lines ending
// in a colon), entries ("  name  description") and their continuation lines.
func (s style) usage(text string) string {
	var b strings.Builder
	lines := strings.Split(strings.TrimSuffix(text, "\n"), "\n")
	for i, line := range lines {
		// A heading introduces indented entries; prose may end in a colon too.
		heading := line != "" && line[0] != ' ' && strings.HasSuffix(line, ":") &&
			(i+1 == len(lines) || strings.HasPrefix(lines[i+1], "  "))
		switch {
		case strings.HasPrefix(line, "usage: "):
			b.WriteString(s.bold("", "Usage:") + "\n  " + s.synopsis(strings.TrimPrefix(line, "usage: ")))
		case heading:
			b.WriteString(s.bold("", line))
		case strings.HasPrefix(line, "   "):
			b.WriteString(s.paint(s.muted, line))
		case strings.HasPrefix(line, "  "):
			b.WriteString(s.entry(line[2:]))
		default:
			b.WriteString(line)
		}
		b.WriteByte('\n')
	}
	return b.String()
}

// synopsis styles "origo cmd [flags] <arg>": the command bold, optional parts
// muted, required arguments in the flag color.
func (s style) synopsis(line string) string {
	var b strings.Builder
	depth, value := 0, false
	for i, word := range strings.Split(line, " ") {
		if i > 0 {
			b.WriteByte(' ')
		}
		opens := strings.HasPrefix(word, "[")
		switch {
		case depth > 0 || opens:
			b.WriteString(s.paint(s.muted, word))
		case value:
			b.WriteString(s.paint(s.flagType, word))
		case strings.HasPrefix(word, "<"), strings.HasPrefix(word, "-"):
			b.WriteString(s.paint(s.flag, word))
		default:
			b.WriteString(s.bold(s.command, word))
		}
		// A required flag's value follows it, as in --against baseline.json.
		value = depth == 0 && !opens && strings.HasPrefix(word, "-") && !strings.Contains(word, "=")
		depth += strings.Count(word, "[") - strings.Count(word, "]")
	}
	return b.String()
}

// entry styles "name  description": a command bold, a flag and its value in the
// flag colors, the description muted, as an app's help lists commands.
func (s style) entry(line string) string {
	// A flag's name may hold its value after one space; a command's name is one
	// word, which a long one leaves one space from its description.
	sep := " "
	if strings.HasPrefix(line, "-") {
		sep = "  "
	}
	name, desc := line, ""
	if i := strings.Index(line, sep); i > 0 {
		name, desc = line[:i], line[i:]
	}
	if name == "origo" {
		// An example command line, with an optional shell comment.
		cmdLine, comment, _ := strings.Cut(line, "#")
		code := strings.TrimRight(cmdLine, " ")
		out := "  " + s.paint(s.command, code) + cmdLine[len(code):]
		if strings.Contains(line, "#") {
			out += s.paint(s.muted, "#"+comment)
		}
		return out
	}
	var styled string
	if strings.HasPrefix(name, "-") {
		flagName, value, _ := strings.Cut(name, " ")
		styled = s.paint(s.flag, flagName)
		if value != "" {
			styled += " " + s.paint(s.flagType, value)
		}
	} else {
		styled = s.bold(s.command, name)
	}
	pad := strings.TrimLeft(desc, " ")
	return "  " + styled + desc[:len(desc)-len(pad)] + s.paint(s.muted, pad)
}

// flags lists the flags of fs as "--name type  usage (default x)", aligned.
func (s style) flags(fs *flag.FlagSet) string {
	type row struct{ name, typ, usage, def string }
	var rows []row
	width := 0
	fs.VisitAll(func(f *flag.Flag) {
		typ, use := flag.UnquoteUsage(f)
		r := row{name: "--" + f.Name, typ: typ, usage: use}
		switch {
		case f.DefValue == "" || f.DefValue == "false" || f.DefValue == "0" || f.DefValue == "0s":
		case typ == "string":
			r.def = fmt.Sprintf("(default %q)", f.DefValue)
		default:
			r.def = "(default " + f.DefValue + ")"
		}
		rows = append(rows, r)
		w := len(r.name)
		if typ != "" {
			w += 1 + len(typ)
		}
		width = max(width, w)
	})
	var b strings.Builder
	for _, r := range rows {
		cell := s.paint(s.flag, r.name)
		if r.typ != "" {
			cell += " " + s.paint(s.flagType, r.typ)
		}
		b.WriteString("  " + term.PadRight(cell, width) + "  " + s.paint(s.muted, r.usage))
		if r.def != "" {
			b.WriteString(" " + s.paint(s.border, r.def))
		}
		b.WriteByte('\n')
	}
	return b.String()
}

// table paints the header line of a table that text/tabwriter aligned, which
// counts escape bytes as width and so must not see them.
func (s style) table(out string) string {
	head, rest, ok := strings.Cut(out, "\n")
	if !ok || !s.on {
		return out
	}
	return s.bold(s.muted, head) + "\n" + rest
}

// severity paints a check finding's severity: errors in the color of a required
// flag, warnings in the color of a flag type.
func (s style) severity(sev string) string {
	switch check.Severity(sev) {
	case check.SeverityError:
		return s.bold(s.required, sev)
	case severityInfo:
		return s.paint(s.muted, sev)
	}
	return s.bold(s.flagType, sev)
}

// diagnostic formats a check finding as "file:line:col: severity code: message",
// the form editors and CI read, with only its parts painted.
func (s style) diagnostic(d check.Diagnostic) string {
	head := s.severity(string(d.Severity)) + " " + s.paint(s.subtitle, d.Code) + ":"
	msg := d.Message
	if s.on {
		msg = term.Sanitize(msg)
	}
	if d.File == "" {
		return head + " " + msg
	}
	pos := fmt.Sprintf("%s:%d", d.File, d.Line)
	if d.Column > 0 {
		pos += ":" + strconv.Itoa(d.Column)
	}
	if s.on {
		pos = term.Sanitize(pos)
	}
	return s.paint(s.muted, pos+":") + " " + head + " " + msg
}

// printPlan lists the files of a generator's plan, "create" in green.
func printPlan(w io.Writer, plan *scaffold.Plan) {
	s := styleFor(w)
	if !s.on {
		plan.Print(w)
		return
	}
	var b strings.Builder
	plan.Print(&b)
	for line := range strings.Lines(b.String()) {
		if strings.HasPrefix(line, " ") { // an entry an update inserts
			_, _ = fmt.Fprint(w, s.paint(s.command, term.Sanitize(strings.TrimSuffix(line, "\n")))+"\n")
			continue
		}
		verb, path, _ := strings.Cut(strings.TrimSuffix(line, "\n"), " ")
		_, _ = fmt.Fprintf(w, "%s %s\n", s.bold(s.ok, verb), term.Sanitize(path))
	}
}

// next paints what to do once the files exist, line by line, so each line closes
// its own color.
func (s style) next(text string) string {
	if !s.on {
		return text
	}
	var b strings.Builder
	for line := range strings.Lines(text) {
		body := strings.TrimSuffix(line, "\n")
		code := strings.TrimLeft(body, " ")
		b.WriteString(body[:len(body)-len(code)] + s.paint(s.command, code) + line[len(body):])
	}
	return b.String()
}

// table aligns columns like text/tabwriter and paints the header once aligned.
type table struct {
	*tabwriter.Writer
	buf *strings.Builder
	w   io.Writer
}

func newTable(w io.Writer) table {
	buf := new(strings.Builder)
	return table{Writer: tabwriter.NewWriter(buf, 0, 0, 2, ' ', 0), buf: buf, w: w}
}

// Flush aligns the rows written so far and writes them to the output.
func (t table) Flush() error {
	if err := t.Writer.Flush(); err != nil {
		return err
	}
	_, err := io.WriteString(t.w, styleFor(t.w).table(t.buf.String()))
	t.buf.Reset()
	return err
}
