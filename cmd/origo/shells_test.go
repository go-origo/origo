//go:build unix

package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// shellCase is a command line typed up to the cursor and the words its Tab
// offers. Shells differ in what they add after a word (a space, a slash), so
// the words are compared without it.
type shellCase struct {
	line string
	want []string
}

var shellCases = []shellCase{
	{"origo make:mo", []string{"make:model", "make:module"}},
	{"origo dev --gr", []string{"--grace"}},
	{"origo make:command he", []string{"hello."}},
	{"origo completion z", []string{"zsh"}},
	{"origo new --with=cli,m", []string{"--with=cli,mail", "--with=cli,mail/postmark", "--with=cli,mail/resend", "--with=cli,mail/ses", "--with=cli,mcp"}},
	{"origo -C bo", []string{"bootstrap"}},
}

// TestCompletionInShells loads each script into the real shell, where it is
// installed, and completes command lines through it. CI installs every shell.
func TestCompletionInShells(t *testing.T) {
	if testing.Short() {
		t.Skip("runs shells")
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	wrapper := "#!/bin/sh\nORIGO_TEST_MAIN=1 exec '" + self + "' \"$@\"\n"
	if err := os.WriteFile(filepath.Join(bin, "origo"), []byte(wrapper), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	app := t.TempDir()
	for _, f := range []string{"go.mod", "hello/greet.go", "bootstrap/bootstrap.go"} {
		path := filepath.Join(app, f)
		if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("module example.com/app\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	shells := []struct {
		name string
		// script completes $LINE and prints one candidate a line.
		script string
		args   []string
	}{
		{"bash", `eval "$(origo completion bash)"
COMP_LINE=$LINE; COMP_POINT=${#LINE}; COMPREPLY=()
_origo 2>/dev/null
printf '%s\n' "${COMPREPLY[@]}"`, []string{"--norc", "--noprofile", "-c"}},
		{"fish", `origo completion fish | source
# string replace fails when it replaces nothing, as for a word without a
# description.
complete -C "$LINE" | string replace -r '\t.*' ''; true`, []string{"--no-config", "-c"}},
		{"pwsh", `origo completion powershell | Out-String | Invoke-Expression
(TabExpansion2 -inputScript $env:LINE -cursorColumn $env:LINE.Length).CompletionMatches | ForEach-Object { $_.CompletionText }`, []string{"-NoProfile", "-NonInteractive", "-Command"}},
	}
	for _, sh := range shells {
		t.Run(sh.name, func(t *testing.T) {
			path, err := exec.LookPath(sh.name)
			if err != nil {
				t.Skipf("%s is not installed", sh.name)
			}
			for _, c := range shellCases {
				cmd := exec.CommandContext(t.Context(), path, append(sh.args, sh.script)...)
				cmd.Dir = app
				cmd.Env = append(os.Environ(), "LINE="+c.line)
				out, err := cmd.CombinedOutput()
				if err != nil {
					t.Fatalf("%q: %v\n%s", c.line, err, out)
				}
				var got []string
				for line := range strings.Lines(string(out)) {
					word := strings.TrimPrefix(strings.TrimPrefix(strings.TrimRight(line, " /\\\r\n"), "./"), ".\\")
					// fish and PowerShell print the whole word; bash only what
					// follows the last = or : of the word.
					if i := strings.LastIndexAny(c.line, " "); i >= 0 && sh.name == "bash" {
						typed := c.line[i+1:]
						if j := strings.LastIndexAny(typed, "=:"); j >= 0 {
							word = typed[:j+1] + word
						}
					}
					if word != "" {
						got = append(got, word)
					}
				}
				slices.Sort(got)
				if !slices.Equal(got, c.want) {
					t.Errorf("%s: %q completes to %q, want %q", sh.name, c.line, got, c.want)
				}
			}
		})
	}
}
