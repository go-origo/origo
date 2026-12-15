package main

import (
	"bytes"
	"flag"
	"fmt"
	"strings"
	"testing"

	"github.com/go-origo/origo/internal/check"
	"github.com/go-origo/origo/internal/term"
)

func TestPlainStyleWritesThePlainText(t *testing.T) {
	var b bytes.Buffer
	writeMainUsage(&b)
	if b.String() != usage {
		t.Fatalf("help to a buffer is styled:\n%q", b.String())
	}
	fs := flag.NewFlagSet("x", flag.ContinueOnError)
	fs.Bool("strict", false, "fail on warnings too")
	b.Reset()
	writeUsage(&b, checkUsage, fs)
	if want := checkUsage + "  -strict\n    \tfail on warnings too\n"; b.String() != want {
		t.Fatalf("got %q, want %q", b.String(), want)
	}
	d := check.Diagnostic{Code: "unclosed", Severity: check.SeverityError, File: "a.go", Line: 3, Column: 7, Message: "chain not closed"}
	if got := (style{}).diagnostic(d); got != "a.go:3:7: error unclosed: chain not closed" {
		t.Fatalf("diagnostic = %q", got)
	}
	d.File = ""
	if got := (style{}).diagnostic(d); got != "error unclosed: chain not closed" {
		t.Fatalf("diagnostic = %q", got)
	}
}

func TestColorStyleKeepsTheText(t *testing.T) {
	for _, dark := range []bool{true, false} {
		s := colorStyle(dark)
		d := check.Diagnostic{Code: "unclosed", Severity: check.SeverityWarning, File: "a.go", Line: 3, Message: "chain \x1b[31mnot\x1b[0m closed"}
		got := s.diagnostic(d)
		if !strings.Contains(got, "\x1b[") || term.Sanitize(got) != "a.go:3: warning unclosed: chain not closed" {
			t.Fatalf("dark=%v: diagnostic = %q", dark, got)
		}
		if strings.Contains(got, "\x1b[31m") {
			t.Fatalf("dark=%v: the message's own escapes are kept: %q", dark, got)
		}
	}
}

func TestStyledUsage(t *testing.T) {
	s := colorStyle(true)
	out := s.usage(usage)
	plain := plainText(out)
	lines := strings.Split(plain, "\n")
	if lines[0] != "Usage:" || !strings.HasPrefix(lines[1], "  origo [-C dir]") {
		t.Fatalf("usage line: %q", lines[:2])
	}
	if got, want := strings.Join(lines[2:], "\n"), usage[strings.Index(usage, "\n")+1:]; got != want {
		t.Fatalf("styled help changes the text:\n%s\nwant:\n%s", got, want)
	}
	for _, c := range []struct{ text, code string }{
		{"Commands every app has:", term.Bold},
		{"make:migration", term.Bold + s.command},
		{"-C", s.flag},
		{"dir", s.flagType},
	} {
		if !strings.Contains(out, c.code+c.text+term.Reset) {
			t.Errorf("%q is not painted with %q", c.text, c.code)
		}
	}
	// Prose that ends in a colon is no heading.
	if strings.Contains(out, term.Bold+"origo builds") {
		t.Error("prose before a non-indented line is painted as a heading")
	}
}

func TestStyledFlagsAlign(t *testing.T) {
	fs := flag.NewFlagSet("x", flag.ContinueOnError)
	fs.Bool("json", false, "print JSON")
	fs.String("env-file", "", "read `file`")
	fs.Duration("grace", 0, "wait")
	fs.String("dir", "database/migrations", "the package")
	got := plainText(colorStyle(true).flags(fs))
	want := strings.Join([]string{
		`  --dir string      the package (default "database/migrations")`,
		`  --env-file file   read file`,
		`  --grace duration  wait`,
		`  --json            print JSON`,
	}, "\n") + "\n"
	if got != want {
		t.Fatalf("flags:\n%s\nwant:\n%s", got, want)
	}
	if !strings.Contains(got, `(default "database/migrations")`) || strings.Contains(got, "(default 0s)") {
		t.Fatalf("defaults: %q", got)
	}
}

func TestTablePaintsTheAlignedHeader(t *testing.T) {
	var plain, color bytes.Buffer
	for _, w := range []*bytes.Buffer{&plain, &color} {
		tw := newTable(w)
		_, _ = fmt.Fprintln(tw, "MODEL\tTABLE")
		_, _ = fmt.Fprintln(tw, "models.Post\tposts")
		_ = tw.Flush()
	}
	styled := colorStyle(true).table(plain.String())
	if plainText(styled) != plain.String() {
		t.Fatalf("painting changes the table: %q", styled)
	}
	if !strings.HasPrefix(styled, term.Bold) || strings.Count(styled, term.Reset) != 1 {
		t.Fatalf("header not painted alone: %q", styled)
	}
	if plain.String() != "MODEL        TABLE\nmodels.Post  posts\n" {
		t.Fatalf("table = %q", plain.String())
	}
}

// plainText removes the escape sequences of styled output, line by line.
func plainText(s string) string {
	lines := strings.Split(s, "\n")
	for i, l := range lines {
		lines[i] = term.Sanitize(l)
	}
	return strings.Join(lines, "\n")
}
