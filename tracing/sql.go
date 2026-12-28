package tracing

import "strings"

// sanitizeSQL returns query with each literal replaced by "?" and without comments,
// which can hold values too. Placeholders, identifiers and keywords stay. It reports
// false for a query it cannot read, such as one with a string that does not end.
func sanitizeSQL(query string) (string, bool) {
	var out strings.Builder
	out.Grow(len(query))
	for i := 0; i < len(query); {
		c, rest := query[i], query[i:]
		end := 1
		switch {
		case strings.HasPrefix(rest, "--"):
			if end = strings.IndexByte(rest, '\n'); end < 0 {
				end = len(rest)
			}
		case strings.HasPrefix(rest, "/*"):
			if end = commentEnd(rest); end < 0 {
				return "", false
			}
			out.WriteByte(' ')
		case c == '\'':
			if end = quoteEnd(rest, false); end < 0 {
				return "", false
			}
			out.WriteByte('?')
		case c == '"':
			if end = quoteEnd(rest, false); end < 0 {
				return "", false
			}
			out.WriteString(rest[:end])
		case c == '$':
			tag := 1
			for tag < len(rest) && isWord(rest[tag]) {
				tag++
			}
			if tag == len(rest) || rest[tag] != '$' || tag > 1 && isDigit(rest[1]) { // $1, or $name on SQLite
				end = tag
				out.WriteString(rest[:end])
				break
			}
			tag++ // $tag$ ... $tag$
			body := strings.Index(rest[tag:], rest[:tag])
			if body < 0 {
				return "", false
			}
			end = tag + body + tag
			out.WriteByte('?')
		case c == '?' || (c == ':' || c == '@') && len(rest) > 1 && !isDigit(rest[1]): // ?1, :name and @name
			for end < len(rest) && isWord(rest[end]) {
				end++
			}
			out.WriteString(rest[:end])
		case isDigit(c) || c == '.' && len(rest) > 1 && isDigit(rest[1]):
			for end < len(rest) && (isWord(rest[end]) || rest[end] == '.' ||
				(rest[end] == '+' || rest[end] == '-') && (rest[end-1] == 'e' || rest[end-1] == 'E')) {
				end++
			}
			out.WriteByte('?')
		case isWord(c):
			for end < len(rest) && (isWord(rest[end]) || rest[end] == '$') {
				end++
			}
			if end == len(rest) || rest[end] != '\'' || end > 1 || !strings.ContainsRune("eEbBxXnN", rune(c)) {
				out.WriteString(rest[:end])
				break
			}
			// E'...' and its kind: only an E string has backslash escapes.
			str := quoteEnd(rest[1:], c == 'e' || c == 'E')
			if str < 0 {
				return "", false
			}
			end = 1 + str
			out.WriteByte('?')
		default:
			out.WriteByte(c)
		}
		i += end
	}
	return strings.TrimSpace(out.String()), true
}

// quoteEnd returns the end of the text that starts with a quote, or -1. A doubled
// quote does not end it.
func quoteEnd(s string, backslash bool) int {
	for i := 1; i < len(s); i++ {
		switch {
		case s[i] == '\\' && backslash:
			i++
		case s[i] != s[0]:
		case i+1 < len(s) && s[i+1] == s[0]:
			i++
		default:
			return i + 1
		}
	}
	return -1
}

// commentEnd returns the end of a block comment, or -1. They nest in PostgreSQL. In
// SQLite they do not, and one that holds "/*" then does not end here.
func commentEnd(s string) int {
	depth := 0
	for i := 0; i+1 < len(s); i++ {
		switch s[i : i+2] {
		case "/*":
			depth++
			i++
		case "*/":
			depth--
			i++
			if depth == 0 {
				return i + 1
			}
		}
	}
	return -1
}

func isDigit(c byte) bool { return c >= '0' && c <= '9' }

func isWord(c byte) bool {
	return c == '_' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || isDigit(c) || c >= 0x80
}

// tableOf returns the table that a statement of sanitizeSQL reads or writes, such as
// orders or shop.orders, or "" when it names none first.
func tableOf(operation, sql string) string {
	after := ""
	switch operation {
	case "SELECT", "DELETE":
		after = "FROM"
	case "INSERT", "REPLACE":
		after = "INTO"
	case "UPDATE":
		after = "UPDATE"
	default:
		return ""
	}
	depth := 0
	for tok, rest := token(sql); tok != ""; tok, rest = token(rest) {
		switch {
		case tok == "(":
			depth++
		case tok == ")":
			depth--
		case depth == 0 && strings.EqualFold(tok, after):
			return tableName(rest, after == "FROM")
		}
	}
	return ""
}

// tableName reads the name at the start of sql. A name before a parenthesis is a
// function where a table is read, and the start of the columns where one is written.
func tableName(sql string, read bool) string {
	tok, rest := token(sql)
	if strings.EqualFold(tok, "ONLY") {
		tok, rest = token(rest)
	}
	if tok == "" || tok[0] != '"' && !isWord(tok[0]) {
		return ""
	}
	name := strings.Trim(tok, `"`)
	next, rest := token(rest)
	for next == "." {
		tok, rest = token(rest)
		name += "." + strings.Trim(tok, `"`)
		next, rest = token(rest)
	}
	if read && next == "(" {
		return ""
	}
	return name
}

// token returns the first word, quoted identifier or other character of sql, and
// what follows it.
func token(sql string) (tok, rest string) {
	sql = strings.TrimLeft(sql, " \t\r\n")
	if sql == "" {
		return "", ""
	}
	end := 1
	if sql[0] == '"' {
		end = quoteEnd(sql, false)
	} else if isWord(sql[0]) {
		for end < len(sql) && isWord(sql[end]) {
			end++
		}
	}
	return sql[:end], sql[end:]
}
