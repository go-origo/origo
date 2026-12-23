package main

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

func TestTakeFlag(t *testing.T) {
	for _, tc := range []struct {
		args  []string
		value string
		found bool
		rest  []string
	}{
		{[]string{"-o", "x"}, "", false, []string{"-o", "x"}},
		{[]string{"--ts", "a.ts", "-o", "x"}, "a.ts", true, []string{"-o", "x"}},
		{[]string{"-o=x", "-ts=a.ts"}, "a.ts", true, []string{"-o=x"}},
		{[]string{"--", "--ts", "a"}, "", false, []string{"--", "--ts", "a"}},
		{[]string{"--ts"}, "", true, nil},
	} {
		v, found, rest := takeFlag(tc.args, "ts")
		if v != tc.value || found != tc.found || !slices.Equal(rest, tc.rest) {
			t.Errorf("takeFlag(%q) = %q %v %q", tc.args, v, found, rest)
		}
	}
}

// fakeRunner writes a package runner named name into dir: it copies the spec to
// the -o file, or fails when fail is set.
func fakeRunner(t *testing.T, dir, name string, fail bool) {
	t.Helper()
	script := "#!/bin/sh\nwhile [ \"$1\" != openapi-typescript ]; do shift; done\ncp \"$2\" \"$4\"\n"
	if fail {
		script = "#!/bin/sh\necho " + name + " is offline >&2\nexit 1\n"
	}
	if err := os.WriteFile(filepath.Join(dir, name), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
}

func TestOpenAPITS(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fake runners are shell scripts")
	}
	for _, tc := range []struct {
		name    string
		runners map[string]bool // name: fails
		code    int
		stderr  string
	}{
		{"bunx", map[string]bool{"bunx": false, "npx": false}, 0, ""},
		{"pnpm without bun", map[string]bool{"pnpm": false}, 0, ""},
		{"npx without bun", map[string]bool{"npx": false}, 0, ""},
		{"falls back when bunx fails", map[string]bool{"bunx": true, "npx": false}, 0, "bunx openapi-typescript failed"},
		{"every runner fails", map[string]bool{"bunx": true, "npx": true}, 2, "failed with every runner"},
		{"no runner", nil, 2, "install Bun, pnpm or Node.js"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bin, dir := t.TempDir(), t.TempDir()
			for name, fail := range tc.runners {
				fakeRunner(t, bin, name, fail)
			}
			// PATH holds only the fake runners and what their shell scripts need: without
			// runners, not /usr/bin, where a real npx may be.
			path := bin
			if len(tc.runners) > 0 {
				path += string(os.PathListSeparator) + "/bin" + string(os.PathListSeparator) + "/usr/bin"
			}
			t.Setenv("PATH", path)
			r := runFake(t, "", nil, "-C", dir, "openapi:dump", "--ts", "api.d.ts")
			if r.code != tc.code || !strings.Contains(r.stderr, tc.stderr) {
				t.Fatalf("%+v", r)
			}
			if tc.code != 0 {
				return
			}
			if b, err := os.ReadFile(filepath.Join(dir, "api.d.ts")); err != nil || !strings.Contains(string(b), "3.1.0") {
				t.Fatalf("api.d.ts = %q, %v", b, err)
			}
		})
	}

	// With -o the spec stays where the user asked; without --ts the app answers alone.
	bin, dir := t.TempDir(), t.TempDir()
	fakeRunner(t, bin, "npx", false)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+"/bin"+string(os.PathListSeparator)+"/usr/bin")
	r := runFake(t, "", nil, "-C", dir, "openapi:dump", "-o", "spec.json", "--ts=types.d.ts")
	if _, err := os.Stat(filepath.Join(dir, "spec.json")); r.code != 0 || err != nil {
		t.Fatalf("%+v %v", r, err)
	}
	if r = runFake(t, "", nil, "openapi:dump"); r.code != 0 {
		t.Fatalf("%+v", r)
	}
}
