package mail

import (
	"html"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestTextFromHTML(t *testing.T) {
	for name, tt := range map[string]struct{ html, want string }{
		"paragraphs, links and headings": {
			"<h1>Your order\n shipped</h1><h2>Next</h2><h3>Soon</h3><p>Hi <b>Ada</b>,\n   order 42 is on its way.</p>" +
				`<p><a href="https://example.com/track">Track it</a></p>` +
				`<p>Ask <a href="mailto:help@example.com">help@example.com</a> or <a href="https://example.com">https://example.com</a></p>`,
			"Your order shipped\n==================\n\nNext\n----\n\nSoon\n\nHi Ada, order 42 is on its way.\n\nTrack it: https://example.com/track\n\nAsk help@example.com or https://example.com",
		},
		"links that go nowhere": {
			`<p><a href="#ZgotmplZ">Pay</a> <a href="javascript:x()">Run</a> <a>Plain</a> <a href="https://example.com/a"><img src="a.png"></a></p>`,
			"Pay Run Plain https://example.com/a",
		},
		"entities": {"<p>Q&amp;A &lt;b&gt; &copy; A&nbsp;B &amp;amp;</p>", "Q&A <b> © A B &amp;"},
		"tables": {
			`<table role="presentation"><tr><td>Shop</td></tr><tr><td>Body</td></tr></table>` +
				`<table><thead><tr><th>Item</th><th>Price</th></tr></thead><tbody><tr><td>Mug<td>12</tr><tr><td></td></tr></tbody></table>`,
			"Shop\n\nBody\n\nItem | Price\nMug | 12",
		},
		"table that lays out a mail": {
			`<table><tr><td><h1>Hello</h1><p>First.</p><p>Second.</p><ul><li>a</li><li>b</li></ul></td></tr></table>`,
			"Hello\n=====\n\nFirst.\n\nSecond.\n\n- a\n- b",
		},
		"data with paragraphs": {
			`<table><tr><th>Item</th><th>Price</th></tr><tr><td><p>Mug</p></td><td><p>12</p></td></tr></table>`,
			"Item | Price\nMug | 12",
		},
		"too deep for the parser": {strings.Repeat("<div>", 600) + "Hi", ""},
		"quotes, lists and preformatted text": {
			"<blockquote><p>One</p><p>Two</p></blockquote><ul><li>A<li>B</ul><ol><li>First</li><li><p>Second</p><p>more</p></li></ol>" +
				"<p>x<br>y</p><pre>  keep\n    this</pre><hr>",
			"    One\n\n    Two\n\n- A\n- B\n\n1. First\n2. Second\n   more\n\nx\ny\n\n  keep\n    this\n\n---",
		},
		"nothing to show": {
			`<html><head><title>T</title><style>p{}</style></head><body><!-- c --><script>alert(1)</script><style>p{}</style><noscript>n</noscript><img src="a.png"></body></html>`,
			"",
		},
		"broken markup": {"<p>Open <b>bold</p><p>Next</i> 3 < 4 <", "Open bold\n\nNext 3 < 4 <"},
	} {
		t.Run(name, func(t *testing.T) {
			if got := textFromHTML(tt.html); got != tt.want {
				t.Errorf("got %q, want %q", got, tt.want)
			}
		})
	}
}

func FuzzTextFromHTML(f *testing.F) {
	for _, s := range []string{
		"", "plain", "<p>a</p>", "a\n\n===", `"><script>x</script>`, "<table><tr><td>a<td>b</table>",
		"<ol><li><ul><li>a", "<blockquote><pre>\n a", "&#x1F600;&nbsp;", `<a href="https://example.com">x</a>`,
	} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		textFromHTML(s)
		// The parser drops NUL bytes.
		if !utf8.ValidString(s) || strings.Contains(s, "\x00") {
			return
		}
		// Data that a template escaped comes out as it was, in one line.
		want := strings.Join(strings.Fields(s), " ")
		if got := textFromHTML("<p>" + html.EscapeString(s) + "</p>"); got != want {
			t.Errorf("text %q, want %q", got, want)
		}
	})
}
