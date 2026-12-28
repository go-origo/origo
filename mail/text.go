package mail

import (
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/net/html"
	"golang.org/x/net/html/atom"
)

// This file is adapted from Laravel for Go (MIT license, see views/LICENSE).

// textFromHTML converts markup, or nothing that html.Parse refuses, into a plain-text body: paragraphs become blocks, headings
// are underlined, links show their URLs, lists keep their markers, and data tables become
// rows of cells. A <head>, scripts, styles, and comments disappear.
func textFromHTML(markup string) string {
	doc, err := html.Parse(strings.NewReader(markup))
	if err != nil {
		return "" // no text body is better than one with tags
	}
	return strings.Join(blocks(doc), "\n\n")
}

type textWriter struct {
	blocks []string
	line   []byte
}

func blocks(n *html.Node) []string {
	var w textWriter
	w.children(n)
	w.flush()
	return w.blocks
}

func (w *textWriter) children(n *html.Node) {
	for child := range n.ChildNodes() {
		switch child.Type {
		case html.TextNode:
			w.text(child.Data)
		case html.ElementNode:
			w.element(child)
		case html.DocumentNode:
			w.children(child)
		}
	}
}

// text adds inline text, collapsing each run of whitespace to one space.
func (w *textWriter) text(text string) {
	for i, word := range splitWhitespace(text) {
		if i > 0 && len(w.line) > 0 && w.line[len(w.line)-1] != ' ' && w.line[len(w.line)-1] != '\n' {
			w.line = append(w.line, ' ')
		}
		w.line = append(w.line, word...)
	}
}

func (w *textWriter) element(n *html.Node) {
	if n.Data == "table" && isDataTable(n) {
		w.table(n)
		return
	}

	switch n.Data {
	case "head", "script", "style", "template", "title", "noscript":
		return
	case "br":
		w.line = append(w.line, '\n')
	case "hr":
		w.block("---")
	case "img":
		if alt := attribute(n, "alt"); strings.TrimSpace(alt) != "" {
			w.text(alt)
		}
	case "a":
		w.link(n)
	case "h1", "h2":
		title := inline(n)
		rule := "="
		if n.Data == "h2" {
			rule = "-"
		}
		w.block(title + "\n" + strings.Repeat(rule, utf8.RuneCountInString(title)))
	case "h3", "h4", "h5", "h6":
		w.block(inline(n))
	case "blockquote":
		for _, quoted := range blocks(n) {
			w.block(indent(quoted, "    ", "    "))
		}
	case "ul", "ol":
		w.list(n)
	case "li":
		w.block("- " + strings.Join(blocks(n), "\n"))
	case "pre":
		w.flush()
		if text := strings.Trim(rawText(n), "\n"); text != "" {
			w.blocks = append(w.blocks, text)
		}
	case "address", "article", "aside", "body", "center", "dd", "div", "dl", "dt", "figcaption", "figure",
		"footer", "form", "header", "html", "main", "nav", "p", "section", "table", "tbody", "td", "tfoot", "th", "thead", "tr":
		w.flush()
		w.children(n)
		w.flush()
	default:
		w.children(n)
	}
}

// link writes a link's text and its URL, or only one of them when they're
// the same or the link goes nowhere.
func (w *textWriter) link(n *html.Node) {
	text := inline(n)
	href := strings.TrimSpace(attribute(n, "href"))
	shown := strings.TrimPrefix(href, "mailto:")
	linked := href != "" && !strings.HasPrefix(href, "#") && !strings.HasPrefix(href, "javascript:")

	switch {
	case !linked || text == shown:
		w.text(text)
	case text == "":
		w.text(shown)
	default:
		w.text(text + ": " + shown)
	}
}

func (w *textWriter) list(n *html.Node) {
	var items []string
	number := 0
	for item := range n.ChildNodes() {
		if item.Type != html.ElementNode || item.Data != "li" {
			continue
		}
		number++
		marker := "- "
		if n.Data == "ol" {
			marker = strconv.Itoa(number) + ". "
		}
		text := indent(strings.Join(blocks(item), "\n"), marker, strings.Repeat(" ", len(marker)))
		if strings.TrimSpace(text) != "" {
			items = append(items, text)
		}
	}
	if len(items) > 0 {
		w.block(strings.Join(items, "\n"))
	}
}

// isDataTable tells a table of data from one that only lays out a mail: that one says so
// with its role or, having no <th>, has cells with blocks in them.
func isDataTable(n *html.Node) bool {
	if attribute(n, "role") == "presentation" {
		return false
	}
	layout := false
	for _, cell := range cells(n) {
		if cell.Data == "th" {
			return true
		}
		layout = layout || hasBlock(cell)
	}
	return !layout
}

func hasBlock(n *html.Node) bool {
	for child := range n.Descendants() {
		switch child.DataAtom {
		case atom.H1, atom.H2, atom.H3, atom.H4, atom.H5, atom.H6, atom.P, atom.Div, atom.Ul, atom.Ol, atom.Table, atom.Blockquote, atom.Pre, atom.Hr:
			return true
		}
	}
	return false
}

// cells returns the <td> and <th> of the table n, without those of tables inside it.
func cells(n *html.Node) []*html.Node {
	var all []*html.Node
	for child := range n.ChildNodes() {
		switch child.Data {
		case "td", "th":
			all = append(all, child)
		case "thead", "tbody", "tfoot", "tr":
			all = append(all, cells(child)...)
		}
	}
	return all
}

func (w *textWriter) table(n *html.Node) {
	var lines []string
	for _, cells := range rows(n) {
		if line := strings.Join(cells, " | "); strings.TrimSpace(line) != "" {
			lines = append(lines, line)
		}
	}
	if len(lines) > 0 {
		w.block(strings.Join(lines, "\n"))
	}
}

func (w *textWriter) block(text string) {
	w.flush()
	if strings.TrimSpace(text) != "" {
		w.blocks = append(w.blocks, text)
	}
}

// flush ends the line of inline text as a block.
func (w *textWriter) flush() {
	lines := strings.Split(string(w.line), "\n")
	for i, line := range lines {
		lines[i] = strings.TrimSpace(line)
	}
	if text := strings.Trim(strings.Join(lines, "\n"), "\n"); text != "" {
		w.blocks = append(w.blocks, text)
	}
	w.line = w.line[:0]
}

func inline(n *html.Node) string {
	return strings.Join(strings.Fields(strings.Join(blocks(n), " ")), " ")
}

// rawText returns n's text with its whitespace as it is, for <pre>.
func rawText(n *html.Node) string {
	var text strings.Builder
	for child := range n.ChildNodes() {
		switch {
		case child.Type == html.TextNode:
			text.WriteString(child.Data)
		case child.Type == html.ElementNode && child.Data == "br":
			text.WriteString("\n")
		default:
			text.WriteString(rawText(child))
		}
	}
	return text.String()
}

func rows(n *html.Node) [][]string {
	var all [][]string
	for child := range n.ChildNodes() {
		if child.Type != html.ElementNode {
			continue
		}
		switch child.Data {
		case "tr":
			var cells []string
			for cell := range child.ChildNodes() {
				if cell.Type == html.ElementNode && (cell.Data == "td" || cell.Data == "th") {
					cells = append(cells, inline(cell))
				}
			}
			all = append(all, cells)
		case "thead", "tbody", "tfoot":
			all = append(all, rows(child)...)
		}
	}
	return all
}

func attribute(n *html.Node, name string) string {
	for _, attr := range n.Attr {
		if attr.Key == name {
			return attr.Val
		}
	}
	return ""
}

// indent prefixes block's first line with first and each later line with
// rest.
func indent(block, first, rest string) string {
	lines := strings.Split(block, "\n")
	for i, line := range lines {
		prefix := rest
		if i == 0 {
			prefix = first
		}
		if line == "" {
			lines[i] = strings.TrimRight(prefix, " ")
		} else {
			lines[i] = prefix + line
		}
	}
	return strings.Join(lines, "\n")
}

// splitWhitespace splits text at every whitespace character, keeping the
// empty pieces between adjacent ones.
func splitWhitespace(text string) []string {
	var words []string
	start := 0
	for i, r := range text {
		if unicode.IsSpace(r) {
			words = append(words, text[start:i])
			start = i + utf8.RuneLen(r)
		}
	}
	return append(words, text[start:])
}
