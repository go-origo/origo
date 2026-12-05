// Package term provides zero-dependency TTY detection, ANSI SGR styling, and rounded Unicode boxes.
package term

import (
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"unicode/utf8"
)

// ANSI 256-color SGR codes inspired by Charmbracelet / Lipgloss defaults.
const (
	Reset  = "\x1b[0m"
	Bold   = "\x1b[1m"
	Dim    = "\x1b[2m"
	Violet = "\x1b[38;5;99m"
	Pink   = "\x1b[38;5;205m"
	Cyan   = "\x1b[38;5;86m"
	Green  = "\x1b[38;5;42m"
	Amber  = "\x1b[38;5;214m"
	Muted  = "\x1b[38;5;245m"
	Border = "\x1b[38;5;240m"
)

// IsTTY reports whether w writes to an interactive character device.
func IsTTY(w io.Writer) bool {
	f, ok := w.(*os.File)
	if !ok || f == nil {
		return false
	}
	fi, err := f.Stat()
	if err != nil {
		return false
	}
	return fi.Mode()&os.ModeCharDevice != 0
}

// ColorEnabled reports whether w supports styled ANSI output.
func ColorEnabled(w io.Writer) bool {
	return IsTTY(w) && os.Getenv("NO_COLOR") == "" && os.Getenv("TERM") != "dumb"
}

// IsDarkBackground reports whether the terminal background appears to be dark.
// Uses COLORFGBG when present and defaults to true otherwise.
func IsDarkBackground() bool {
	raw := strings.TrimSpace(os.Getenv("COLORFGBG"))
	if raw == "" {
		return true
	}
	parts := strings.Split(raw, ";")
	last := strings.TrimSpace(parts[len(parts)-1])
	bg, err := strconv.Atoi(last)
	if err != nil {
		return true
	}
	return bg != 7 && bg != 15
}

// ColorCode converts a hex (#RGB or #RRGGBB), ANSI 256 index ("0"-"255"), or raw SGR code to an escape sequence.
func ColorCode(spec string) string {
	spec = strings.TrimSpace(spec)
	if spec == "" {
		return ""
	}
	if strings.HasPrefix(spec, "\x1b[") {
		return spec
	}
	if hex, ok := strings.CutPrefix(spec, "#"); ok {
		r, g, b, ok := parseHexColor(hex)
		if !ok {
			return ""
		}
		return fmt.Sprintf("\x1b[38;2;%d;%d;%dm", r, g, b)
	}
	if n, err := strconv.Atoi(spec); err == nil && n >= 0 && n <= 255 {
		return fmt.Sprintf("\x1b[38;5;%dm", n)
	}
	return ""
}

func parseHexColor(hex string) (r, g, b uint8, ok bool) {
	switch len(hex) {
	case 3:
		rv, rErr := strconv.ParseUint(hex[0:1], 16, 8)
		gv, gErr := strconv.ParseUint(hex[1:2], 16, 8)
		bv, bErr := strconv.ParseUint(hex[2:3], 16, 8)
		if rErr != nil || gErr != nil || bErr != nil {
			return 0, 0, 0, false
		}
		return uint8(rv * 17), uint8(gv * 17), uint8(bv * 17), true
	case 6:
		rv, rErr := strconv.ParseUint(hex[0:2], 16, 8)
		gv, gErr := strconv.ParseUint(hex[2:4], 16, 8)
		bv, bErr := strconv.ParseUint(hex[4:6], 16, 8)
		if rErr != nil || gErr != nil || bErr != nil {
			return 0, 0, 0, false
		}
		return uint8(rv), uint8(gv), uint8(bv), true
	default:
		return 0, 0, 0, false
	}
}

// Paint wraps s with the given SGR code and Reset when enabled.
func Paint(enabled bool, code, s string) string {
	if !enabled || code == "" || s == "" {
		return s
	}
	return code + s + Reset
}

// VisibleLen returns the rune count of s ignoring ANSI CSI escape sequences.
func VisibleLen(s string) int {
	n := 0
	for i := 0; i < len(s); {
		if s[i] == '\x1b' && i+1 < len(s) && s[i+1] == '[' {
			i += 2
			for i < len(s) {
				b := s[i]
				i++
				if b >= 0x40 && b <= 0x7e {
					break
				}
			}
			continue
		}
		_, size := utf8.DecodeRuneInString(s[i:])
		n++
		i += size
	}
	return n
}

// PadRight pads s with ASCII spaces up to width visible columns.
func PadRight(s string, width int) string {
	n := VisibleLen(s)
	if n >= width {
		return s
	}
	return s + strings.Repeat(" ", width-n)
}

// Box renders sections inside a rounded Unicode border with dividers between sections.
func Box(sections [][]string, color bool) string {
	return BoxWithBorder(sections, color, Border)
}

// BoxWithBorder renders sections inside a rounded Unicode border using borderCode when color is true.
func BoxWithBorder(sections [][]string, color bool, borderCode string) string {
	nonEmpty := make([][]string, 0, len(sections))
	width := 0
	for _, sec := range sections {
		if len(sec) == 0 {
			continue
		}
		nonEmpty = append(nonEmpty, sec)
		for _, line := range sec {
			width = max(width, VisibleLen(line))
		}
	}
	if len(nonEmpty) == 0 {
		return ""
	}
	hline := strings.Repeat("─", width+4)
	var b strings.Builder
	b.WriteString(Paint(color, borderCode, "╭"+hline+"╮"))
	b.WriteByte('\n')
	for si, sec := range nonEmpty {
		if si > 0 {
			b.WriteString(Paint(color, borderCode, "├"+hline+"┤"))
			b.WriteByte('\n')
		}
		for _, line := range sec {
			b.WriteString(Paint(color, borderCode, "│"))
			b.WriteString("  ")
			b.WriteString(PadRight(line, width))
			b.WriteString("  ")
			b.WriteString(Paint(color, borderCode, "│"))
			b.WriteByte('\n')
		}
	}
	b.WriteString(Paint(color, borderCode, "╰"+hline+"╯"))
	b.WriteByte('\n')
	return b.String()
}
