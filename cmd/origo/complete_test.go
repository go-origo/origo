package main

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// completeLines runs "origo __complete" with words and returns its lines.
func completeLines(t *testing.T, dir string, words ...string) []string {
	t.Helper()
	var out bytes.Buffer
	if code := completeCmd(t.Context(), dir, ".", words, env{stdout: &out, stderr: &out}); code != 0 {
		t.Fatalf("__complete %q: status %d", words, code)
	}
	return strings.Split(strings.TrimSuffix(out.String(), "\n"), "\n")
}

func values(lines []string) []string {
	var v []string
	for _, l := range lines[:len(lines)-1] {
		value, _, _ := strings.Cut(l, "\t")
		v = append(v, value)
	}
	return v
}

func TestComplete(t *testing.T) {
	root := t.TempDir()
	for _, f := range []string{"go.mod", "todos/todo.go", "app/users/user.go", "app/README.md", ".git/HEAD"} {
		path := filepath.Join(root, filepath.FromSlash(f))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("module example.com/app\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []struct {
		words     []string
		want      []string
		directive string
	}{
		{[]string{"make:mo"}, []string{"make:model", "make:module"}, ":space"},
		{[]string{"-C", "x", "vers"}, []string{"version"}, ":space"},
		{[]string{"-C", ""}, nil, ":dirs"},
		{[]string{"--"}, []string{"--", "--help"}, ":space"},
		{[]string{"--", "anything", ""}, nil, ":files"},
		{[]string{"completion", "z"}, []string{"zsh"}, ":space"},
		{[]string{"new", "--d"}, []string{"--dry-run"}, ":space"},
		{[]string{"new", "--with", "c"}, []string{"cli", "cron", "cache", "cache/redis", "cache/database"}, ":nospace"},
		{[]string{"new", "--with=cli,m"}, []string{"--with=cli,mcp", "--with=cli,mail", "--with=cli,mail/resend", "--with=cli,mail/postmark", "--with=cli,mail/ses"}, ":nospace"},
		{[]string{"new", "--with=http,sqlite,s"}, []string{"--with=http,sqlite,session", "--with=http,sqlite,session/redis", "--with=http,sqlite,session/database"}, ":nospace"},
		{[]string{"new", "--replace", ""}, nil, ":dirs"},
		{[]string{"new", "--dry-run", ""}, nil, ":dirs"},
		{[]string{"make:resource", "--channels", "w"}, []string{"ws"}, ":nospace"},
		{[]string{"make:model", "--migration-dir", ""}, nil, ":dirs"},
		{[]string{"make:job", "--sch"}, []string{"--schedule"}, ":space"},
		{[]string{"make:test", "--channels", "c"}, []string{"cli"}, ":nospace"},
		{[]string{"add", "ma"}, []string{"mail", "mail/resend", "mail/postmark", "mail/ses"}, ":space"},
		{[]string{"add", "c"}, []string{"cli", "cron", "cache", "cache/redis", "cache/database"}, ":space"},
		{[]string{"add", "dr"}, []string{"drive", "drive/s3"}, ":space"},
		{[]string{"make:command", ""}, []string{"app/", "todos."}, ":nospace"},
		{[]string{"make:command", "app/"}, []string{"app/users."}, ":nospace"},
		{[]string{"make:command", "todos.Do"}, nil, ":nospace"},
		{[]string{"diff", "--against", ""}, nil, ":files json"},
		{[]string{"diff", "--strict", ""}, nil, ":files json"},
		{[]string{"dev", "--", ""}, nil, ":files"},
		{[]string{"dev", "--no"}, []string{"--no-check"}, ":space"},
		{[]string{"check", "--env-file", ""}, nil, ":files"},
		{[]string{"event:list", "--dis"}, []string{"--dispatches"}, ":space"},
		{[]string{"openapi:dump", "-"}, []string{"-o", "--ts"}, ":space"},
		{[]string{"openapi:dump", "--ts", ""}, nil, ":files"},
		{[]string{"route:list", "--ch"}, nil, ":files"},
	} {
		lines := completeLines(t, root, c.words...)
		if got := values(lines); !slices.Equal(got, c.want) || lines[len(lines)-1] != c.directive {
			t.Errorf("__complete %q = %q %s, want %q %s", c.words, got, lines[len(lines)-1], c.want, c.directive)
		}
	}
}

func TestCompleteDescribesCommands(t *testing.T) {
	lines := completeLines(t, ".", "")
	for _, want := range []string{
		"route:list\tlist the commands and their bindings on each channel",
		"make:middleware\twrite middleware and its test",
		"completion\tprint the shell completion script: bash, zsh, fish or",
		"help\tshow this help",
	} {
		if !slices.Contains(lines, want) {
			t.Errorf("no %q in %q", want, lines)
		}
	}
	// Every command origo runs itself is offered, and reads its flags
	// without running.
	for cmd := range ownCommands {
		if !slices.Contains(values(lines), cmd) {
			t.Errorf("%s is not completed", cmd)
		}
		if commandFlags(t.Context(), cmd) == nil {
			t.Errorf("%s: no flags", cmd)
		}
	}
}

func TestCompletionScripts(t *testing.T) {
	for _, sh := range shells {
		r := runFake(t, "", nil, "completion", sh)
		if r.code != 0 || !strings.Contains(r.stdout, "origo __complete") || len(r.builds) != 0 {
			t.Errorf("completion %s: %d %q", sh, r.code, r.stdout)
		}
	}
	if r := runFake(t, "", nil, "completion", "tcsh"); r.code != 2 || !strings.Contains(r.stderr, "bash, zsh, fish, powershell") {
		t.Errorf("completion tcsh: %d %q", r.code, r.stderr)
	}
	if r := runFake(t, "", nil, "completion"); r.code != 2 || !strings.Contains(r.stderr, "usage: origo completion") {
		t.Errorf("completion: %d %q", r.code, r.stderr)
	}
	if r := runFake(t, "", nil, "-C", "x", "__complete", "-C", "x", "he"); r.code != 0 || r.stdout != "help\tshow this help\n:space\n" || len(r.builds) != 0 {
		t.Errorf("__complete: %d %q", r.code, r.stdout)
	}
}
