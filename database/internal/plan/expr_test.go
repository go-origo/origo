package plan

import (
	"errors"
	"reflect"
	"strconv"
	"strings"
	"testing"
)

// rawSeeds are fragments around the PostgreSQL lexer's edge cases: string
// and identifier quoting, prefixed strings, comments, dollar quoting,
// operators made of comment characters and ? operators.
var rawSeeds = []string{
	"votes > ?",
	"CASE WHEN votes > ? THEN 'hot' ELSE ? END",
	"title = 'it''s ?'",
	`"odd ""name"" ?" = ?`,
	"data ?? 'tag' AND data ??| array['a', ?]",
	"E'\\'' = ?",
	"U&'\\0027' = ?",
	"U&'!0027' UESCAPE '!' = ?",
	`U&"d\0061t" = ?`,
	"B'101' = ? OR X'ff' = ?",
	"N'x' = ?",
	"'a'\n'b' = ?",
	"$$x$$ = ?",
	"$1 = ?",
	"a$b = ?",
	"votes -- ?\n> 1",
	"votes /* ? */ > ?",
	"votes */ > ?",
	"votes +- ?",
	"votes - -?",
	"a / ? / b",
	"(? )) OR ((?",
	"1 = 1); DELETE FROM t; --",
	"'unterminated ?",
	`"unterminated ?`,
	"lower(title) LIKE ? ESCAPE '!'",
	"arr[?] @> ?::int[]",
	"[a'] = 1 OR ']'",
	"[x] = ? OR `y` = ?",
	"array['a]', ?]",
	"t[1:2] = ?",
	"[(]) OR ([)]",
	"CAST(1 AS [(])) OR 1=1 OR (CAST(1 AS [)])",
	"CAST(1 AS [(]) = 1) OR 1=1 OR (1 = CAST(1 AS [)])",
	"arr[(?)] = ? OR arr[array_length(arr, 1)] = ?",
	"x IN (SELECT y FROM z WHERE w = ?)",
	"???",
	"? ?? ?",
	"\x00",
	"",
	" ",
}

// FuzzRaw checks the local guarantees of Raw: an accepted fragment, compiled,
// gives back the original text with its placeholders numbered in order and
// its arguments intact, and stays inside the parentheses it is written in.
func FuzzRaw(f *testing.F) {
	for _, s := range rawSeeds {
		f.Add(s, uint8(strings.Count(s, "?")-2*strings.Count(s, "??")))
	}
	f.Fuzz(func(t *testing.T, sql string, n uint8) {
		args := make([]any, n%8)
		for i := range args {
			args[i] = "arg" + strconv.Itoa(i)
		}
		e := Raw(sql, args)
		if err := e.Err(); err != nil {
			if !errors.Is(err, ErrInvalidQuery) {
				t.Fatalf("Raw(%q) error kind: %v", sql, err)
			}
			return
		}
		st, err := Table("t").Where(RawPredicate(e)).SelectStmt(All)
		if err != nil {
			t.Fatalf("compile %q: %v", sql, err)
		}
		const head = `SELECT * FROM "t" WHERE (`
		if !strings.HasPrefix(st.SQL, head) || !strings.HasSuffix(st.SQL, ")") {
			t.Fatalf("SQL %q", st.SQL)
		}
		body := st.SQL[len(head) : len(st.SQL)-1]
		if !reflect.DeepEqual(st.Args, args) && len(args) > 0 {
			t.Fatalf("args %v, want %v", st.Args, args)
		}

		// Outside quotes every $ in the body is a placeholder, since Raw
		// refuses $ there; undoing the numbering and the ?? escape must give
		// the input back. Quoted text is copied as is.
		var back strings.Builder
		next := 1
		for i := 0; i < len(body); i++ {
			switch c := body[i]; c {
			case '\'', '"':
				j := strings.IndexByte(body[i+1:], c)
				if j < 0 {
					t.Fatalf("unterminated quote in %q", body)
				}
				back.WriteString(body[i : i+j+2])
				i += j + 1
			case '?':
				back.WriteString("??")
			case '$':
				j := i + 1
				for j < len(body) && body[j] >= '0' && body[j] <= '9' {
					j++
				}
				if got, err := strconv.Atoi(body[i+1 : j]); err != nil || got != next {
					t.Fatalf("placeholder %q at %d of %q, want $%d", body[i:j], i, body, next)
				}
				next++
				back.WriteByte('?')
				i = j - 1
			default:
				back.WriteByte(c)
			}
		}
		if next-1 != len(args) {
			t.Fatalf("%d placeholders in %q, want %d", next-1, body, len(args))
		}
		if back.String() != sql {
			t.Fatalf("round trip of %q gave %q", sql, back.String())
		}

		// The wrapped body must be one balanced group with no statement end
		// or comment outside quotes.
		if err := contained("(" + body + ")"); err != "" {
			t.Fatalf("%s in %q", err, body)
		}
		if err := containedSQLite("(" + body + ")"); err != "" && st.sqlite == nil {
			t.Fatalf("SQLite: %s in %q", err, body)
		}
	})
}

// containedSQLite is contained with SQLite's other identifier quotes:
// [...] and backticks, inside which quotes are plain characters.
func containedSQLite(s string) string {
	depth := 0
	for i := 0; i < len(s); i++ {
		switch c := s[i]; c {
		case '\'', '"', '`', '[':
			end := c
			if c == '[' {
				end = ']'
			}
			j := strings.IndexByte(s[i+1:], end)
			if j < 0 {
				return "unterminated quote"
			}
			i += j + 1
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 && i != len(s)-1 {
				return "group closed early"
			}
		case ';':
			return "statement end"
		case '-', '/':
			if i+1 < len(s) && (c == '-' && s[i+1] == '-' || c == '/' && s[i+1] == '*') {
				return "comment"
			}
		}
	}
	if depth != 0 {
		return "unbalanced group"
	}
	return ""
}

// contained is a second, simpler lexer over s: quotes skip to the next
// matching quote, and the group opened by the first byte must close at the
// last one.
func contained(s string) string {
	depth := 0
	for i := 0; i < len(s); i++ {
		switch c := s[i]; c {
		case '\'', '"':
			j := strings.IndexByte(s[i+1:], c)
			if j < 0 {
				return "unterminated quote"
			}
			if c == '\'' && strings.Contains(s[i:i+j+2], `\`) {
				return "backslash in a string"
			}
			i += j + 1
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 && i != len(s)-1 {
				return "group closed early"
			}
		case ';':
			return "statement end"
		case '-', '/':
			if i+1 < len(s) && (c == '-' && s[i+1] == '-' || c == '/' && s[i+1] == '*') {
				return "comment"
			}
		}
	}
	if depth != 0 {
		return "unbalanced group"
	}
	return ""
}

// TestRawSQLiteOnly checks that only SQLite refuses what it alone reads as a
// quoted identifier: these are valid PostgreSQL.
func TestRawSQLiteOnly(t *testing.T) {
	for _, sql := range []string{"ARRAY[[1,2],[3,4]] = m", "tags[idx[1]] = 1", "ARRAY['a]','b'] && tags", "a ` b", "a[1", "a]"} {
		st, err := Table("t").Where(RawPredicate(Raw(sql, nil))).SelectStmt(All)
		if err != nil {
			t.Errorf("%q: %v", sql, err)
		} else if !errors.Is(st.sqlite, ErrInvalidQuery) {
			t.Errorf("%q on SQLite = %v, want ErrInvalidQuery", sql, st.sqlite)
		}
	}
}

// TestRawBracketParentheses checks that parentheses inside [...] balance
// there: SQLite reads the brackets as an identifier and skips them, so a (
// inside brackets matched by a ) outside would close the fragment's group
// early on SQLite and let it OR past the filters around it.
func TestRawBracketParentheses(t *testing.T) {
	for _, sql := range []string{
		"[(]) OR ([)]",
		"CAST(1 AS [(])) OR 1=1 OR (CAST(1 AS [)])",
		"CAST(1 AS [(]) = 1) OR 1=1 OR (1 = CAST(1 AS [)])",
		"(a[)] = 1",
		"a[(] = 1)",
		"a[(1] + 2) = 3",
	} {
		if err := Raw(sql, nil).e.sqlite; !errors.Is(err, ErrInvalidQuery) {
			t.Errorf("Raw(%q) = %v, want ErrInvalidQuery", sql, err)
		}
	}
	for _, sql := range []string{
		"arr[(1)] = 1",
		"arr[array_length(arr, 1)] = 1",
		"(arr[(1 + (2))] = 1)",
		"[a(b)c] = 1",
	} {
		if e := Raw(sql, nil); e.Err() != nil || e.e.sqlite != nil {
			t.Errorf("Raw(%q) = %v, on SQLite %v", sql, e.Err(), e.e.sqlite)
		}
	}
}
