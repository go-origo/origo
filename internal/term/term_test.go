package term

import (
	"bytes"
	"strings"
	"testing"
)

func TestPaintAndVisibleLen(t *testing.T) {
	if got := Paint(false, Violet, "hello"); got != "hello" {
		t.Fatalf("Paint(false) = %q, want %q", got, "hello")
	}
	styled := Paint(true, Bold+Violet, "hello")
	if !strings.HasPrefix(styled, Bold+Violet) || !strings.HasSuffix(styled, Reset) {
		t.Fatalf("Paint(true) = %q", styled)
	}
	if got := VisibleLen(styled + " " + Paint(true, Cyan, "世界")); got != 8 {
		t.Fatalf("VisibleLen = %d, want 8", got)
	}
	padded := PadRight(styled, 9)
	if VisibleLen(padded) != 9 || !strings.HasSuffix(padded, "    ") {
		t.Fatalf("PadRight = %q (visible=%d)", padded, VisibleLen(padded))
	}
}

func TestColorEnabledOnBuffer(t *testing.T) {
	if IsTTY(&bytes.Buffer{}) {
		t.Fatal("bytes.Buffer should not be reported as a TTY")
	}
	if ColorEnabled(&bytes.Buffer{}) {
		t.Fatal("bytes.Buffer should not enable ANSI colors")
	}
}

func TestBoxAlignment(t *testing.T) {
	plain := Box([][]string{
		{"origo Server v0.4.0", "http://127.0.0.1:8080"},
		{"Register: 12"},
	}, false)
	lines := strings.Split(strings.TrimSuffix(plain, "\n"), "\n")
	if len(lines) != 6 {
		t.Fatalf("plain box lines = %d:\n%s", len(lines), plain)
	}
	wantLen := VisibleLen(lines[0])
	for i, line := range lines {
		if VisibleLen(line) != wantLen {
			t.Fatalf("plain line %d width = %d, want %d: %q", i, VisibleLen(line), wantLen, line)
		}
	}
	if !strings.HasPrefix(lines[0], "╭") || !strings.HasPrefix(lines[3], "├") || !strings.HasPrefix(lines[5], "╰") {
		t.Fatalf("unexpected box borders:\n%s", plain)
	}

	colored := Box([][]string{
		{Paint(true, Bold+Violet, "origo") + " " + Paint(true, Cyan, "v0.4.0")},
		{Paint(true, Green, "Register: 12")},
	}, true)
	cLines := strings.Split(strings.TrimSuffix(colored, "\n"), "\n")
	wantColoredLen := VisibleLen(cLines[0])
	for i, line := range cLines {
		if VisibleLen(line) != wantColoredLen {
			t.Fatalf("colored line %d visible width = %d, want %d: %q", i, VisibleLen(line), wantColoredLen, line)
		}
	}
	if !strings.Contains(colored, Violet) || !strings.Contains(colored, Border) {
		t.Fatalf("colored box missing ANSI sequences: %q", colored)
	}

	customBorder := BoxWithBorder([][]string{{"custom"}}, true, ColorCode("#FF5FD8"))
	if !strings.Contains(customBorder, "\x1b[38;2;255;95;216m") {
		t.Fatalf("custom border missing RGB SGR: %q", customBorder)
	}
}

func TestColorCodeAndIsDarkBackground(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want string
	}{
		{"#FF5FD8", "\x1b[38;2;255;95;216m"},
		{"#3af", "\x1b[38;2;51;170;255m"},
		{"99", "\x1b[38;5;99m"},
		{"\x1b[38;5;42m", "\x1b[38;5;42m"},
		{"\x1b[m", "\x1b[m"},
		{"\x1b[2J", ""},
		{"\x1b[31m\x1b]0;pwned\a", ""},
		{"\x1b[31", ""},
		{"\x1b]8;;http://x\a", ""},
		{"", ""},
		{"#zzzzzz", ""},
		{"256", ""},
		{"invalid", ""},
	} {
		if got := ColorCode(tc.in); got != tc.want {
			t.Errorf("ColorCode(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}

	t.Setenv("COLORFGBG", "")
	if !IsDarkBackground() {
		t.Fatal("unset COLORFGBG should default to dark background")
	}
	t.Setenv("COLORFGBG", "0;15")
	if IsDarkBackground() {
		t.Fatal("COLORFGBG=0;15 should detect light background")
	}
	t.Setenv("COLORFGBG", "15;0")
	if !IsDarkBackground() {
		t.Fatal("COLORFGBG=15;0 should detect dark background")
	}
	t.Setenv("COLORFGBG", "bad")
	if !IsDarkBackground() {
		t.Fatal("invalid COLORFGBG should fall back to dark background")
	}
}

func TestSanitize(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"plain text", "plain text"},
		{"a\u061c\u200b\u202e\u2067\ufeffb", "ab"},
		{"héllo 世界", "héllo 世界"},
		{"red\x1b[31mtext\x1b[0m", "redtext"},
		{"clear\x1b[2J\x1b[H", "clear"},
		{"title\x1b]0;pwned\aafter", "titleafter"},
		{"link\x1b]8;;http://evil\x1b\\x\x1b]8;;\x1b\\", "linkx"},
		{"a\nb\rc\td\x00e\x7f", "abcde"},
		{"c1\u009b31m", "c131m"},
		{"bad\xffutf8", "badutf8"},
		{"trailing\x1b", "trailing"},
		{"unterminated\x1b[31", "unterminated"},
		{"esc\x1bcx", "escx"},
	} {
		if got := Sanitize(tc.in); got != tc.want {
			t.Errorf("Sanitize(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestBoxSplitsEmbeddedNewlines(t *testing.T) {
	box := Box([][]string{{"title"}, {"first line\nsecond, longer line"}}, false)
	lines := strings.Split(strings.TrimSuffix(box, "\n"), "\n")
	if len(lines) != 6 {
		t.Fatalf("box lines = %d:\n%s", len(lines), box)
	}
	for i, line := range lines {
		if VisibleLen(line) != VisibleLen(lines[0]) {
			t.Fatalf("line %d misaligned: %q", i, line)
		}
	}
}
