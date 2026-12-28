package main

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const appManifestJSON = `{"schemaVersion": 1, "origo": "(devel)", "app": {}, "channels": ["cli", "http"], "modules": [], "events": [],
"commands": [
 {"id": "todos.Create", "at": "routes.go:7", "summary": "Create a todo", "bindings": {"cli": {"address": "todo create"}, "http": {"method": "POST", "address": "/todos"}},
  "inputs": {"cli": {"schema": {"type": "object", "properties": {"title": {"type": "string", "description": "what to do"}, "tags": {"type": "array"}}, "required": ["title"]},
   "outside": [{"kind": "flag", "name": "trace-id"}]}}},
 {"id": "todos.List", "at": "routes.go:8", "summary": "List the todos", "bindings": {"cli": {"address": "todo list"}}},
 {"id": "migrate.Status", "at": "migrate.go:1", "summary": "Show the migrations", "bindings": {"cli": {"address": "migrate:status"}}},
 {"id": "check.Run", "at": "x.go:1", "summary": "an app command named like origo's", "bindings": {"cli": {"address": "check"}}},
 {"id": "web.Only", "at": "routes.go:9", "bindings": {"http": {"method": "GET", "address": "/only"}}}
]}`

func cacheEnv(t *testing.T) (env, string) {
	t.Helper()
	cache := t.TempDir()
	return env{stdout: io.Discard, stderr: io.Discard, cacheDir: func(string, string) (string, error) { return cache, nil }}, cache
}

func TestCompleteAppCommands(t *testing.T) {
	e, cache := cacheEnv(t)
	complete := func(words ...string) []string {
		var out bytes.Buffer
		e.stdout = &out
		if code := completeCmd(t.Context(), ".", ".", words, e); code != 0 {
			t.Fatalf("__complete %q: %d", words, code)
		}
		return strings.Split(strings.TrimSuffix(out.String(), "\n"), "\n")
	}
	// Before origo has seen a manifest, the app's commands complete files.
	if got := complete("todo", ""); !slices.Equal(got, []string{":files"}) {
		t.Fatalf("without a manifest: %q", got)
	}
	if err := os.WriteFile(filepath.Join(cache, manifestFile), []byte(appManifestJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		words []string
		want  []string
	}{
		{[]string{"to"}, []string{"todo\tcommands of the app", ":space"}},
		{[]string{"migrate:"}, []string{"migrate:status\tShow the migrations", ":space"}},
		// origo's own check comes first, once.
		{[]string{"chec"}, []string{"check\tfind mistakes without running the app: the origo analyzer and", ":space"}},
		{[]string{"todo", ""}, []string{"create\tCreate a todo", "list\tList the todos", ":space"}},
		{[]string{"todo", "create", "--t"}, []string{"--tags", "--title\t(required) what to do", "--trace-id", ":space"}},
		{[]string{"todo", "create", "--title", "x", "--h"}, []string{"--help\tshow the command's help", ":space"}},
		{[]string{"todo", "create", ""}, []string{":files"}},
		{[]string{"--", "to"}, []string{"todo\tcommands of the app", ":space"}},
		{[]string{"--", "check", "--"}, []string{"--help\tshow the command's help", ":space"}},
		{[]string{"nope", ""}, []string{":files"}},
	} {
		if got := complete(c.words...); !slices.Equal(got, c.want) {
			t.Errorf("__complete %q = %q, want %q", c.words, got, c.want)
		}
	}
}

func TestAppManifestIsSavedForCompletion(t *testing.T) {
	t.Setenv("ORIGO_FAKE_APP", "1")
	e, cache := cacheEnv(t)
	e.build = func(context.Context, string, string, io.Writer) (string, func(), error) { return os.Args[0], nil, nil }
	if _, err := appManifest(t.Context(), ".", ".", e); err != nil {
		t.Fatal(err)
	}
	if m := loadManifest(".", ".", e); m == nil || len(m.Commands) != 1 {
		t.Fatalf("saved manifest: %+v", m)
	}
	// A manifest that does not decode is not kept.
	saveManifest(".", ".", e, []byte("{"))
	if m := loadManifest(".", ".", e); m == nil {
		t.Fatal("a broken write replaced the manifest")
	}
	if m, err := refreshManifest(t.Context(), ".", ".", os.Args[0], e); err != nil || len(m.Commands) != 1 {
		t.Fatalf("refreshed manifest: %+v, %v", m, err)
	}
	entries, _ := os.ReadDir(cache)
	if len(entries) != 1 || entries[0].Name() != manifestFile {
		t.Fatalf("cache holds %v", entries)
	}
}
