// Package dbmeta holds the struct mapping rules of origo/database: column and
// table naming, the db and model tag grammar, and the normalized descriptors
// both the runtime (from reflect) and origo check (from go/types) build. It
// sees neither reflect nor go/types: each adapter translates its type into a
// Struct first, so the two can never disagree on a rule.
package dbmeta

import "strings"

// MaxIdent is the longest identifier segment accepted, PostgreSQL's stock limit.
const MaxIdent = 63

// ValidIdent reports whether s is one identifier segment: ASCII
// [A-Za-z_][A-Za-z0-9_]* of at most MaxIdent bytes.
func ValidIdent(s string) bool {
	if s == "" || len(s) > MaxIdent {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c == '_', c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z':
		case c >= '0' && c <= '9' && i > 0:
		default:
			return false
		}
	}
	return true
}

// Snake converts a Go identifier to snake_case, splitting at acronym
// boundaries: UserID → user_id, HTTPServerID → http_server_id,
// GitHubToken → git_hub_token.
func Snake(s string) string {
	var b strings.Builder
	b.Grow(len(s) + 4)
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 'A' && c <= 'Z' {
			if i > 0 {
				prev := s[i-1]
				nextLower := i+1 < len(s) && s[i+1] >= 'a' && s[i+1] <= 'z'
				if prev >= 'a' && prev <= 'z' || prev >= '0' && prev <= '9' || prev >= 'A' && prev <= 'Z' && nextLower {
					b.WriteByte('_')
				}
			}
			c += 'a' - 'A'
		}
		b.WriteByte(c)
	}
	return b.String()
}

// Plural pluralizes the last word of a snake_case name with a small fixed rule
// set: -s, -x, -z, -ch, -sh take -es; a consonant before -y becomes -ies;
// everything else takes -s. Irregular names declare TableName instead.
func Plural(s string) string {
	switch {
	case strings.HasSuffix(s, "s"), strings.HasSuffix(s, "x"), strings.HasSuffix(s, "z"),
		strings.HasSuffix(s, "ch"), strings.HasSuffix(s, "sh"):
		return s + "es"
	case len(s) > 1 && s[len(s)-1] == 'y' && !strings.ContainsRune("aeiou", rune(s[len(s)-2])):
		return s[:len(s)-1] + "ies"
	}
	return s + "s"
}

// TableName returns the conventional table of a Go type name: Post → posts,
// BlogPost → blog_posts, Category → categories.
func TableName(typeName string) string { return Plural(Snake(typeName)) }

// Suggest returns the candidate closest to name within an edit distance of 2,
// or "". Ties pick the first candidate in the given order.
func Suggest(name string, candidates []string) string {
	if len(name) > 64 {
		return ""
	}
	best, bestD := "", 3
	for _, c := range candidates {
		if d := distance(name, c, bestD); d < bestD {
			best, bestD = c, d
		}
	}
	return best
}

// distance is the Levenshtein distance between a and b, or max when it is at
// least max.
func distance(a, b string, max int) int {
	if d := len(a) - len(b); d >= max || -d >= max {
		return max
	}
	prev := make([]int, len(b)+1)
	cur := make([]int, len(b)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(a); i++ {
		cur[0] = i
		rowMin := i
		for j := 1; j <= len(b); j++ {
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}
			cur[j] = min(prev[j]+1, cur[j-1]+1, prev[j-1]+cost)
			rowMin = min(rowMin, cur[j])
		}
		if rowMin >= max {
			return max
		}
		prev, cur = cur, prev
	}
	return min(prev[len(b)], max)
}
