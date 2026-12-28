package httpclienttest

import (
	"strings"
	"testing"
)

// slowMatch is the definition of a pattern: any text, then the pattern with any text at each *.
func slowMatch(pattern, text string) bool {
	if pattern == "" {
		return text == ""
	}
	if pattern[0] == '*' {
		for i := range len(text) + 1 {
			if slowMatch(pattern[1:], text[i:]) {
				return true
			}
		}
		return false
	}
	return text != "" && pattern[0] == text[0] && slowMatch(pattern[1:], text[1:])
}

func FuzzPattern(f *testing.F) {
	f.Add("GET api.github.com/repos/*", "GET", "https://api.github.com/repos/acme/shop")
	f.Add("a*b*ab", "POST", "aabab")
	f.Add("*", "GET", "https://h/%0A%zz")
	f.Add("GET *\xff*", "GET", "https://h/\xff")
	f.Fuzz(func(t *testing.T, text, method, url string) {
		if len(text) > 30 || len(url) > 60 || strings.Count(text, "*") > 4 {
			return // slowMatch is exponential
		}
		p := parsePattern(text)
		p.matches(&Request{Method: method, URL: url})
		if p.method != "" && (!strings.HasPrefix(text, p.method+" ") || p.matches(&Request{Method: p.method + "X", URL: url})) {
			t.Errorf("%q has the method %q", text, p.method)
		}
		rest := strings.Join(p.parts, "*")
		if got, want := p.matchesText(url), slowMatch("*"+rest, url); got != want {
			t.Errorf("%q and %q: got %v, want %v", rest, url, got, want)
		}
	})
}
