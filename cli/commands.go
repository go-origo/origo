package cli

import (
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"io"
	"strings"
	"text/tabwriter"

	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/channel"
)

const (
	commandsName    = "commands"
	commandsUsage   = "commands [--json]"
	commandsSummary = "List every command and its channel bindings"
)

// listedCommand is one row of "commands --json". Bindings maps each attached
// channel name to the command's address on it.
type listedCommand struct {
	Summary  string            `json:"summary,omitzero"`
	At       string            `json:"at"`
	Bindings map[string]string `json:"bindings"`
}

type commandListing struct {
	channels []string
	rows     []listedCommand
}

// newListing keeps commands reachable through at least one attached channel:
// commands only callable with Call are not part of the app's surface.
func newListing(b *core.Built) commandListing {
	var l commandListing
	for _, name := range channel.Names {
		if b.HasChannel(channel.Key{}, name) {
			l.channels = append(l.channels, name)
		}
	}
	for _, info := range b.All(channel.Key{}) {
		row := listedCommand{Summary: info.Doc.Summary, At: info.At, Bindings: map[string]string{}}
		for _, ch := range l.channels {
			if addr := info.Address(ch); addr != "" {
				row.Bindings[ch] = strings.TrimSpace(info.Method(ch) + " " + addr)
			}
		}
		if len(row.Bindings) > 0 {
			l.rows = append(l.rows, row)
		}
	}
	return l
}

func (c *CommandLine) listCommands(args []string) error {
	asJSON := false
	for _, arg := range args {
		switch arg {
		case "--json", "-json", "--json=true":
			asJSON = true
		case "--json=false":
			asJSON = false
		default:
			msg := fmt.Sprintf("unknown flag or argument %q\nusage: %s", arg, commandsUsage)
			return core.ChannelError(channel.Key{}, core.CategoryInvalid, "invalid_args", msg)
		}
	}
	if asJSON {
		return c.listing.writeJSON(c.out)
	}
	return c.listing.writeTable(c.out)
}

func (l commandListing) writeJSON(w io.Writer) error {
	rows := l.rows
	if rows == nil {
		rows = []listedCommand{}
	}
	b, err := json.Marshal(rows, json.Deterministic(true))
	if err != nil {
		return err
	}
	if text := jsontext.Value(b); text.Indent() == nil {
		b = text
	}
	_, err = fmt.Fprintln(w, string(b))
	return err
}

// writeTable prints plain text without color, so the output stays aligned
// and safe to pipe into other tools.
func (l commandListing) writeTable(w io.Writer) error {
	hasSummary := false
	for _, row := range l.rows {
		hasSummary = hasSummary || row.Summary != ""
	}
	var buf bytes.Buffer
	tw := tabwriter.NewWriter(&buf, 0, 0, 2, ' ', 0)
	header := make([]string, 0, len(l.channels)+1)
	for _, ch := range l.channels {
		header = append(header, strings.ToUpper(ch))
	}
	if hasSummary {
		header = append(header, "SUMMARY")
	}
	fmt.Fprintln(tw, strings.Join(header, "\t"))
	for _, row := range l.rows {
		cells := make([]string, 0, len(header))
		for _, ch := range l.channels {
			cells = append(cells, cellOrDash(row.Bindings[ch]))
		}
		if hasSummary {
			cells = append(cells, strings.Join(strings.Fields(row.Summary), " "))
		}
		fmt.Fprintln(tw, strings.Join(cells, "\t"))
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	// Rows without a summary would end in padding.
	var out strings.Builder
	for line := range strings.Lines(buf.String()) {
		out.WriteString(strings.TrimRight(line, " \n"))
		out.WriteByte('\n')
	}
	_, err := io.WriteString(w, out.String())
	return err
}

func cellOrDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}
