package tsclient

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
)

// typeArg is a named type argument in the name of a $def, such as
// "_example.com_app_todos.Todo" in "Page_example.com_app_todos.Todo".
var typeArg = regexp.MustCompile(`_(?:[a-z0-9.\-]+_)*[a-z0-9\-]+\.([A-Z][A-Za-z0-9]*)`)

// nameDefs gives each of the $defs a TypeScript name: "Todo", or "TodosTodo"
// and "AdminTodo" when two packages have one, and "PageTodo" for a
// Page[todos.Todo], unless two types would share it.
func (g *generator) nameDefs(names []string) {
	short := map[string]int{}
	shorten := func(name string) string {
		return typeArg.ReplaceAllString(strings.TrimPrefix(g.m.Shared[name]+"."+name, "."), "_$1")
	}
	for _, name := range names {
		short[pascal(shorten(name))]++
	}
	for _, name := range names {
		if s := shorten(name); short[pascal(s)] == 1 {
			g.defs[name] = g.typeName(s)
		} else {
			g.defs[name] = g.typeName(name)
		}
	}
}

// typeName is s as a TypeScript type name that nothing else has.
func (g *generator) typeName(s string) string {
	name := pascal(s)
	for i := 2; g.taken[name]; i++ {
		name = pascal(s) + strconv.Itoa(i)
	}
	g.taken[name] = true
	return name
}

// pascal joins the words of s, each with an upper first letter.
func pascal(s string) string {
	var b strings.Builder
	start := true
	for _, r := range s {
		// Letters outside the BMP are no identifiers before ES2015.
		if !unicode.IsLetter(r) && (r < '0' || r > '9') || r > 0xFFFF {
			start = true
			continue
		}
		if b.Len() == 0 && r <= '9' {
			b.WriteByte('T')
		}
		if start {
			r = unicode.ToUpper(r)
		}
		b.WriteRune(r)
		start = false
	}
	if b.Len() == 0 {
		return "Type"
	}
	return b.String()
}

var (
	identifier = regexp.MustCompile(`^[A-Za-z_$][A-Za-z0-9_$]*$`)
	reserved   = []string{
		"arguments", "await", "break", "case", "catch", "class", "const", "continue", "debugger", "default", "delete",
		"do", "else", "enum", "eval", "export", "extends", "false", "finally", "for", "function", "if", "implements",
		"import", "in", "instanceof", "interface", "let", "new", "null", "package", "private", "protected", "public",
		"return", "static", "super", "switch", "this", "throw", "true", "try", "typeof", "var", "void", "while", "with",
		"yield",
	}
)

// key is s as the name of a member.
func key(s string) string {
	switch {
	case s == "__proto__":
		return `["__proto__"]` // plain, it would set the prototype
	case identifier.MatchString(s) && !slices.Contains(reserved, s):
		return s
	}
	return quote(s)
}

func quote(s string) string {
	b, err := json.Marshal(s, jsontext.EscapeForJS(true), jsontext.AllowInvalidUTF8(true))
	if err != nil {
		return `""`
	}
	return string(b)
}
