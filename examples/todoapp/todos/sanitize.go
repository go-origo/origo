package todos

import (
	"io"
	"os"
	"strings"
	"unicode/utf8"
)

// sanitize strips terminal escape sequences, C0/C1, bidi and zero-width controls,
// and invalid UTF-8 so untrusted cells cannot move the cursor or hide output.
func sanitize(s string) string {
	if !strings.ContainsFunc(s, func(r rune) bool { return isControl(r) || r == utf8.RuneError }) {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		switch {
		case r == '\x1b':
			i = skipEscape(s, i+1)
			continue
		case r == utf8.RuneError && size == 1, isControl(r):
		default:
			b.WriteString(s[i : i+size])
		}
		i += size
	}
	return b.String()
}

func isControl(r rune) bool {
	return r < 0x20 || r >= 0x7f && r <= 0x9f || r == 0x061c ||
		r >= 0x200b && r <= 0x200f || r >= 0x202a && r <= 0x202e ||
		r == 0x2060 || r >= 0x2066 && r <= 0x2069 || r == 0xfeff
}

func skipEscape(s string, i int) int {
	if i >= len(s) {
		return i
	}
	switch s[i] {
	case '[':
		for i++; i < len(s); i++ {
			if s[i] >= 0x40 && s[i] <= 0x7e {
				return i + 1
			}
		}
		return i
	case ']', 'P', '^', '_':
		// String sequences end at BEL or ST (ESC backslash).
		for i++; i < len(s); i++ {
			if s[i] == '\a' {
				return i + 1
			}
			if s[i] == '\x1b' && i+1 < len(s) && s[i+1] == '\\' {
				return i + 2
			}
		}
		return i
	default:
		_, size := utf8.DecodeRuneInString(s[i:])
		return i + size
	}
}

func isTTY(w io.Writer) bool {
	f, ok := w.(*os.File)
	if !ok || f == nil {
		return false
	}
	fi, err := f.Stat()
	return err == nil && fi.Mode()&os.ModeCharDevice != 0
}
