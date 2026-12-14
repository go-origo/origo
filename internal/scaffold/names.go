package scaffold

import (
	"strings"
	"unicode"

	"github.com/go-origo/origo/internal/dbmeta"
)

// words splits an identifier written in any common case (CreatePost,
// create_post, create-post, createPost) into lower case words.
func words(s string) []string {
	var out []string
	var cur []rune
	flush := func() {
		if len(cur) > 0 {
			out = append(out, strings.ToLower(string(cur)))
			cur = cur[:0]
		}
	}
	rs := []rune(s)
	for i, r := range rs {
		switch {
		case r == '_' || r == '-' || r == ' ' || r == '.':
			flush()
		case unicode.IsUpper(r) && len(cur) > 0 &&
			(unicode.IsLower(rs[i-1]) || unicode.IsDigit(rs[i-1]) || i+1 < len(rs) && unicode.IsLower(rs[i+1])):
			flush()
			cur = append(cur, r)
		default:
			cur = append(cur, r)
		}
	}
	flush()
	return out
}

// Pascal is CreatePost.
func Pascal(s string) string {
	var b strings.Builder
	for _, w := range words(s) {
		b.WriteString(strings.ToUpper(w[:1]) + w[1:])
	}
	return b.String()
}

// Camel is createPost.
func Camel(s string) string {
	p := Pascal(s)
	if p == "" {
		return ""
	}
	w := words(s)[0]
	return w + p[len(w):]
}

// Snake is create_post.
func Snake(s string) string { return strings.Join(words(s), "_") }

// Kebab is create-post.
func Kebab(s string) string { return strings.Join(words(s), "-") }

// Table is the table name model.Of gives a type: Post is posts.
func Table(typeName string) string { return dbmeta.TableName(typeName) }
