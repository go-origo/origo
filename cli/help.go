package cli

import (
	"fmt"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/go-origo/origo/internal/term"
)

const (
	mcpHelpSummary      = "Run the MCP JSON-RPC 2.0 server over stdio"
	streamHelpNote      = "Streams NDJSON, one item per line."
	maxInlineUsageWidth = 56
	maxSuggestions      = 3
)

type flagPart struct {
	text     string
	required bool
	summary  bool
}

func (cmd *command) helpParts(compact bool) (words string, parts []flagPart) {
	words = strings.Join(cmd.words, " ")
	for _, f := range cmd.flags {
		if f.Required {
			parts = append(parts, flagPart{text: "--" + f.name + " ...", required: true})
		} else {
			parts = append(parts, flagPart{text: "[--" + f.name + "]"})
		}
	}
	if !compact {
		return words, parts
	}
	plainLen := len(words)
	for _, p := range parts {
		plainLen += 1 + len(p.text)
	}
	if plainLen <= maxInlineUsageWidth {
		return words, parts
	}
	reqParts := make([]flagPart, 0, len(parts))
	optCount := 0
	for _, p := range parts {
		if p.required {
			reqParts = append(reqParts, p)
		} else {
			optCount++
		}
	}
	if optCount > 0 {
		label := "[flags]"
		if len(reqParts) > 0 {
			label = fmt.Sprintf("[+%d flags]", optCount)
		}
		reqParts = append(reqParts, flagPart{text: label, summary: true})
	}
	return words, reqParts
}

func formatUsageLine(words string, parts []flagPart, color bool, th resolvedTheme) string {
	var b strings.Builder
	b.WriteString(term.Paint(color, term.Bold+th.command, words))
	for _, p := range parts {
		b.WriteByte(' ')
		if p.required {
			b.WriteString(term.Paint(color, th.flag, p.text))
		} else {
			b.WriteString(term.Paint(color, th.muted, p.text))
		}
	}
	return b.String()
}

// builtins selects the channel's own commands listed after the app's commands.
type builtins struct {
	commands, mcp bool
}

func (b builtins) rows() (names, summaries []string) {
	if b.commands {
		names = append(names, commandsUsage)
		summaries = append(summaries, commandsSummary)
	}
	if b.mcp {
		names = append(names, "mcp")
		summaries = append(summaries, mcpHelpSummary)
	}
	return names, summaries
}

func formatHelp(name string, prefix []string, show []*command, extra builtins, single, color bool, th resolvedTheme) string {
	if single && len(show) == 1 && !extra.mcp {
		return formatSingleHelp(show[0], color, th)
	}
	if color {
		return formatStyledMultiHelp(name, prefix, show, extra, th)
	}
	return formatPlainMultiHelp(show, extra)
}

func formatPlainMultiHelp(show []*command, extra builtins) string {
	usages := make([]string, len(show))
	summaries := make([]string, len(show))
	width := 0
	for i, cmd := range show {
		words, parts := cmd.helpParts(len(show) > 1 || extra.mcp)
		usages[i] = formatUsageLine(words, parts, false, resolvedTheme{})
		summaries[i] = cmd.Doc.Summary
		width = max(width, len(usages[i]))
	}
	names, sums := extra.rows()
	for i, n := range names {
		usages = append(usages, n)
		summaries = append(summaries, sums[i])
		width = max(width, len(n))
	}
	var b strings.Builder
	b.WriteString("Commands:\n")
	for i, usage := range usages {
		if summaries[i] != "" {
			fmt.Fprintf(&b, "  %-*s  %s\n", width, usage, summaries[i])
		} else {
			fmt.Fprintf(&b, "  %s\n", usage)
		}
	}
	return b.String()
}

func formatStyledMultiHelp(name string, prefix []string, show []*command, extra builtins, th resolvedTheme) string {
	names, sums := extra.rows()
	count := len(show) + len(names)
	title := term.Paint(true, term.Bold+th.subtitle, "◎") + " " + term.Paint(true, term.Bold+th.title, "origo") + " " + term.Paint(true, th.subtitle, "CLI")
	if name != "" {
		title = term.Paint(true, term.Bold+th.title, term.Sanitize(name))
	}
	if len(prefix) > 0 {
		title = term.Paint(true, term.Bold+th.title, strings.Join(prefix, " ")) + " " + term.Paint(true, th.subtitle, "commands")
	}
	countLabel := fmt.Sprintf("%d command", count)
	if count != 1 {
		countLabel += "s"
	}
	var b strings.Builder
	b.WriteString(term.BoxWithBorder([][]string{{title + "  " + term.Paint(true, th.muted, countLabel)}}, true, th.border))
	b.WriteByte('\n')
	b.WriteString(term.Paint(true, term.Bold, "Commands:"))
	b.WriteByte('\n')

	usages := make([]string, 0, count)
	summaries := make([]string, 0, count)
	width := 0
	for _, cmd := range show {
		words, parts := cmd.helpParts(true)
		line := formatUsageLine(words, parts, true, th)
		usages = append(usages, line)
		summaries = append(summaries, cmd.Doc.Summary)
		width = max(width, term.VisibleLen(line))
	}
	for i, n := range names {
		line := term.Paint(true, term.Bold+th.command, n)
		usages = append(usages, line)
		summaries = append(summaries, sums[i])
		width = max(width, term.VisibleLen(line))
	}
	for i, line := range usages {
		b.WriteString("  ")
		if summaries[i] != "" {
			b.WriteString(term.PadRight(line, width))
			b.WriteString("  ")
			b.WriteString(term.Paint(true, th.muted, summaries[i]))
		} else {
			b.WriteString(line)
		}
		b.WriteByte('\n')
	}
	b.WriteByte('\n')
	b.WriteString(term.Paint(true, th.muted, `Run "<command> --help" for full flags and details.`))
	b.WriteByte('\n')
	return b.String()
}

func formatSingleHelp(cmd *command, color bool, th resolvedTheme) string {
	words, parts := cmd.helpParts(false)
	var b strings.Builder
	if color {
		header := []string{term.Paint(true, term.Bold+th.title, words)}
		if cmd.Doc.Summary != "" {
			header[0] += "  " + term.Paint(true, th.muted, cmd.Doc.Summary)
		}
		sections := [][]string{header}
		if cmd.Doc.Description != "" {
			sections = append(sections, []string{cmd.Doc.Description})
		}
		b.WriteString(term.BoxWithBorder(sections, true, th.border))
	} else {
		b.WriteString(words)
		if cmd.Doc.Summary != "" {
			b.WriteString("  " + cmd.Doc.Summary)
		}
		b.WriteByte('\n')
		if cmd.Doc.Description != "" {
			fmt.Fprintf(&b, "\n  %s\n", strings.ReplaceAll(cmd.Doc.Description, "\n", "\n  "))
		}
	}
	b.WriteByte('\n')
	b.WriteString(term.Paint(color, term.Bold, "Usage:"))
	b.WriteString("\n  ")
	b.WriteString(formatUsageLine(words, parts, color, th))
	b.WriteByte('\n')
	if cmd.Stream {
		b.WriteString("\n" + term.Paint(color, th.muted, streamHelpNote) + "\n")
	}

	if len(cmd.flags) > 0 {
		b.WriteByte('\n')
		b.WriteString(term.Paint(color, term.Bold, "Flags:"))
		b.WriteByte('\n')
		type flagRow struct{ name, typ, req, note string }
		rows := make([]flagRow, len(cmd.flags))
		nameW, typeW, reqW := 0, 0, 0
		for i, f := range cmd.flags {
			name := "--" + f.name
			typ := describeFlagType(f.ValueType())
			req := "optional"
			if f.Required {
				req = "required"
			}
			var note string
			switch {
			case cmd.needsConfirm && f.name == "yes":
				note = "skip interactive confirmation prompt"
			case f.outside:
				note = "flag only"
			}
			rows[i] = flagRow{name: name, typ: typ, req: req, note: note}
			nameW = max(nameW, len(name))
			typeW = max(typeW, len(typ))
			reqW = max(reqW, len(req))
		}
		for _, row := range rows {
			reqCode := th.muted
			if row.req == "required" {
				reqCode = term.Bold + th.required
			}
			fmt.Fprintf(&b, "  %s  %s  %s",
				term.Paint(color, th.flag, term.PadRight(row.name, nameW)),
				term.Paint(color, th.flagType, term.PadRight(row.typ, typeW)),
				term.Paint(color, reqCode, term.PadRight(row.req, reqW)),
			)
			if row.note != "" {
				b.WriteString("  ")
				b.WriteString(term.Paint(color, th.muted, row.note))
			}
			b.WriteByte('\n')
		}
	}
	if cmd.needsConfirm {
		b.WriteByte('\n')
		b.WriteString(term.Paint(color, term.Bold, "Confirmation:"))
		b.WriteString("\n  ")
		b.WriteString(term.Paint(color, th.required, "Prompts before execution (pass --yes to skip)."))
		b.WriteByte('\n')
	}
	return b.String()
}

func describeFlagType(t reflect.Type) string {
	if t == nil {
		return "string"
	}
	if t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if t == reflect.TypeFor[time.Duration]() {
		return "duration"
	}
	if t.Kind() == reflect.Slice {
		if t.Elem().Kind() == reflect.Uint8 {
			return "bytes"
		}
		return "[]" + describeFlagType(t.Elem())
	}
	if t.Name() != "" && t.PkgPath() != "" {
		return t.Name()
	}
	return t.Kind().String()
}

type suggestion struct {
	phrase  string
	summary string
	tier    int
	dist    int
}

func (c *CommandLine) suggest(args []string) []suggestion {
	var queryWords []string
	for _, a := range args {
		if a == "--" || strings.HasPrefix(a, "-") {
			break
		}
		queryWords = append(queryWords, strings.ToLower(a))
	}
	if len(queryWords) == 0 {
		return nil
	}
	queryPhrase := strings.Join(queryWords, " ")

	type candidate struct {
		words   []string
		phrase  string
		summary string
	}
	cands := make([]candidate, 0, len(c.cmds)+1)
	for _, cmd := range c.cmds {
		cands = append(cands, candidate{
			words:   cmd.words,
			phrase:  strings.Join(cmd.words, " "),
			summary: cmd.Doc.Summary,
		})
	}
	if c.hasMCP {
		cands = append(cands, candidate{
			words:   []string{"mcp"},
			phrase:  "mcp",
			summary: mcpHelpSummary,
		})
	}

	var out []suggestion
	for _, cand := range cands {
		lowerWords := make([]string, len(cand.words))
		for i, w := range cand.words {
			lowerWords[i] = strings.ToLower(w)
		}
		lowerPhrase := strings.Join(lowerWords, " ")
		if lowerPhrase == queryPhrase {
			continue
		}
		leaf := lowerWords[len(lowerWords)-1]

		switch {
		case len(queryWords) < len(lowerWords) && slices.Equal(lowerWords[len(lowerWords)-len(queryWords):], queryWords):
			out = append(out, suggestion{phrase: cand.phrase, summary: cand.summary, tier: 0, dist: 0})
		case len(queryWords) == 1 && slices.Contains(strings.Split(leaf, "-"), queryWords[0]):
			out = append(out, suggestion{phrase: cand.phrase, summary: cand.summary, tier: 1, dist: 0})
		default:
			dFull := editDistance(queryPhrase, lowerPhrase)
			if withinEditBudget(queryPhrase, lowerPhrase, dFull) {
				out = append(out, suggestion{phrase: cand.phrase, summary: cand.summary, tier: 2, dist: dFull})
				continue
			}
			if len(queryWords) == 1 && len(queryWords[0]) >= 3 {
				dLeaf := editDistance(queryWords[0], leaf)
				if withinEditBudget(queryWords[0], leaf, dLeaf) {
					out = append(out, suggestion{phrase: cand.phrase, summary: cand.summary, tier: 3, dist: dLeaf})
				}
			}
		}
	}
	slices.SortFunc(out, func(a, b suggestion) int {
		if a.tier != b.tier {
			return a.tier - b.tier
		}
		if a.dist != b.dist {
			return a.dist - b.dist
		}
		return strings.Compare(a.phrase, b.phrase)
	})
	if len(out) > maxSuggestions {
		out = out[:maxSuggestions]
	}
	return out
}

func withinEditBudget(a, b string, dist int) bool {
	return dist <= 2 && dist*2 < max(len(a), len(b))
}

func editDistance(a, b string) int {
	ar, br := []rune(a), []rune(b)
	if len(ar) == 0 {
		return len(br)
	}
	if len(br) == 0 {
		return len(ar)
	}
	prev := make([]int, len(br)+1)
	curr := make([]int, len(br)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(ar); i++ {
		curr[0] = i
		for j := 1; j <= len(br); j++ {
			cost := 1
			if ar[i-1] == br[j-1] {
				cost = 0
			}
			curr[j] = min(
				prev[j]+1,
				curr[j-1]+1,
				prev[j-1]+cost,
			)
		}
		prev, curr = curr, prev
	}
	return prev[len(br)]
}

func formatSuggestionsError(args []string, sugs []suggestion) string {
	var b strings.Builder
	fmt.Fprintf(&b, "unknown command: %s\n\n", term.Sanitize(strings.Join(args, " ")))
	b.WriteString("Did you mean:\n")
	width := 0
	for _, s := range sugs {
		width = max(width, len(s.phrase))
	}
	for _, s := range sugs {
		b.WriteString("  ")
		b.WriteString(term.PadRight(s.phrase, width))
		if s.summary != "" {
			b.WriteString("  ")
			b.WriteString(s.summary)
		}
		b.WriteByte('\n')
	}
	return strings.TrimSuffix(b.String(), "\n")
}
