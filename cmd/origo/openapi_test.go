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

func TestOpenAPITS(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fake bunx is a shell script")
	}
	dir := t.TempDir()
	bin := t.TempDir()
	script := "#!/bin/sh\n[ \"$1\" = openapi-typescript ] || exit 9\ncp \"$2\" \"$4\"\n"
	if err := os.WriteFile(filepath.Join(bin, "bunx"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	r := runFake(t, "", nil, "-C", dir, "openapi:dump", "--ts", "api.d.ts")
	if r.code != 0 {
		t.Fatalf("%+v", r)
	}
	if b, err := os.ReadFile(filepath.Join(dir, "api.d.ts")); err != nil || !strings.Contains(string(b), "3.1.0") {
		t.Fatalf("api.d.ts = %q, %v", b, err)
	}
	// With -o the spec stays where the user asked.
	r = runFake(t, "", nil, "-C", dir, "openapi:dump", "-o", "spec.json", "--ts=types.d.ts")
	if _, err := os.Stat(filepath.Join(dir, "spec.json")); r.code != 0 || err != nil {
		t.Fatalf("%+v %v", r, err)
	}
	// Without --ts, the app answers alone.
	if r = runFake(t, "", nil, "openapi:dump"); r.code != 0 {
		t.Fatalf("%+v", r)
	}

	t.Setenv("PATH", t.TempDir())
	if r = runFake(t, "", nil, "-C", dir, "openapi:dump", "--ts", "x.d.ts"); r.code != 2 || !strings.Contains(r.stderr, "install bun") {
		t.Fatalf("no bunx: %+v", r)
	}
}
