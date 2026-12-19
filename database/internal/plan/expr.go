package plan

import (
	"strconv"
	"strings"
	"unicode/utf8"
)

// maxExprLen bounds the text of one raw fragment.
const maxExprLen = 1 << 16

// Expr is an immutable raw SQL fragment with ? placeholders, compiled with the
// shared $n counter of the statement it joins. Its zero value is invalid.
type Expr struct{ e *expr }

type expr struct {
	// parts has one more element than args: the text around each placeholder.
	parts []string
	args  []any
	err   error
	// sqlite is why the fragment is refused on SQLite only, or nil.
	sqlite error
}

// Raw parses sql, a developer-written fragment, and binds args to its ?
// placeholders in order; ?? is a literal ?. The fragment must stand alone
// inside the statement it joins, so it fails closed on what could reach
// outside it: statement separators, comments, unbalanced parentheses or
// quotes, $ (positional placeholders and dollar quoting), backslashes in
// string literals, and a ? touching a letter, digit or _, where the number
// would merge with it.
//
// SQLite also quotes identifiers with backticks and [...]. There, and only
// there, a statement fails before it runs when the fragment has a backtick, or
// brackets that nest, do not close at a ] outside quotes or hold unbalanced
// parentheses: PostgreSQL reads them as an operator, subscripts and arrays.
func Raw(sql string, args []any) Expr {
	e := &expr{}
	if err := e.parse(sql); err != nil {
		return Expr{&expr{err: err}}
	}
	if n := len(e.parts) - 1; n != len(args) {
		return Expr{&expr{err: Fail(ErrInvalidQuery, "raw", "", strconv.Itoa(n)+" placeholders but "+strconv.Itoa(len(args))+" arguments")}}
	}
	e.args = make([]any, len(args))
	for i, v := range args {
		switch x := v.(type) {
		case Predicate, Column, Expr:
			return Expr{&expr{err: Fail(ErrInvalidQuery, "raw", "", "argument "+strconv.Itoa(i+1)+" is not a value")}}
		case []byte:
			v = append([]byte(nil), x...)
		}
		e.args[i] = v
	}
	return Expr{e}
}

func rawErr(detail string) error { return Fail(ErrInvalidQuery, "raw", "", detail) }

func (e *expr) parse(sql string) error {
	if strings.TrimSpace(sql) == "" {
		return rawErr("empty fragment")
	}
	if len(sql) > maxExprLen {
		return rawErr("fragment too long")
	}
	if !utf8.ValidString(sql) {
		return rawErr("invalid UTF-8")
	}
	var b strings.Builder
	depth := 0
	// SQLite reads [...] as a quoted identifier, PostgreSQL as a subscript
	// or array: for SQLite, a bracket must close in the fragment, at a ]
	// outside quotes, so that both see the same span. Parentheses inside it
	// count on PostgreSQL only, so they must balance inside it: SQLite, which
	// skips them, then sees the same groups outside brackets.
	notSQLite := func(detail string) {
		if e.sqlite == nil {
			e.sqlite = rawErr(detail + " on SQLite")
		}
	}
	bracket := false
	bracketDepth := 0
	for i := 0; i < len(sql); i++ {
		c := sql[i]
		switch c {
		case '[':
			if bracket {
				notSQLite("nested brackets")
			}
			bracket, bracketDepth = true, depth
		case ']':
			if !bracket {
				notSQLite("unbalanced brackets")
			} else if depth != bracketDepth {
				notSQLite("parentheses inside brackets must close inside them")
			}
			bracket = false
		case '`':
			notSQLite("backticks are not allowed")
		case '\'', '"':
			end := strings.IndexByte(sql[i+1:], c)
			if end < 0 {
				return rawErr("unterminated quote")
			}
			lit := sql[i : i+end+2]
			if bracket && strings.IndexByte(lit, ']') >= 0 {
				notSQLite("a quoted ] inside brackets")
			}
			if c == '\'' && strings.IndexByte(lit, '\\') >= 0 {
				return rawErr(`backslash in a string literal; pass the value as an argument`)
			}
			b.WriteString(lit)
			i += end + 1
			continue
		case '?':
			if i+1 < len(sql) && sql[i+1] == '?' {
				b.WriteByte('?')
				i++
				continue
			}
			// $n would merge with a word character on either side: ?0
			// becomes $10 and a? the identifier a$1.
			if i > 0 && wordByte(sql[i-1]) || i+1 < len(sql) && wordByte(sql[i+1]) {
				return rawErr("a placeholder next to a letter, digit or _; add a space")
			}
			e.parts = append(e.parts, b.String())
			b.Reset()
			continue
		case '(':
			depth++
		case ')':
			if bracket && depth == bracketDepth {
				notSQLite("parentheses inside brackets must close inside them")
			}
			depth--
			if depth < 0 {
				return rawErr("unbalanced parentheses")
			}
		case ';':
			return rawErr("a fragment cannot end the statement")
		case '$':
			return rawErr("use ? placeholders; $ is not allowed outside quotes")
		case 0:
			return rawErr("NUL byte")
		case '-', '/':
			if i+1 < len(sql) && (c == '-' && sql[i+1] == '-' || c == '/' && sql[i+1] == '*') {
				return rawErr("comments are not allowed")
			}
		}
		b.WriteByte(c)
	}
	if depth != 0 {
		return rawErr("unbalanced parentheses")
	}
	if bracket {
		notSQLite("unbalanced brackets")
	}
	e.parts = append(e.parts, b.String())
	return nil
}

// wordByte reports whether c can continue a PostgreSQL identifier or number,
// non-ASCII bytes included.
func wordByte(c byte) bool {
	return c == '_' || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= 0x80
}

// Err returns the construction error of e, or the error of a zero e.
func (e Expr) Err() error {
	if e.e == nil {
		return rawErr("zero Expr; use db.Raw")
	}
	return e.e.err
}

// rawExpr writes e, numbering its placeholders with the statement's counter.
func (w *writer) rawExpr(e *expr) {
	if w.sqlite == nil {
		w.sqlite = e.sqlite
	}
	for i, p := range e.parts {
		w.str(p)
		if i < len(e.args) {
			w.arg(e.args[i])
		}
	}
}

// RawPredicate builds a condition from the boolean fragment e, written in
// parentheses. Its columns are not checked against a model.
func RawPredicate(e Expr) Predicate {
	if err := e.Err(); err != nil {
		return invalid(err)
	}
	return Predicate{&node{op: OpRaw, expr: e.e, depth: 1, size: 1}}
}
