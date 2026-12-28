package tsclient_test

import (
	"regexp"
	"strings"
	"testing"

	"github.com/go-origo/origo/internal/manifest"
	"github.com/go-origo/origo/internal/tsclient"
)

// hostile are names and texts that would end a string, a comment or a name.
var hostile = []string{
	"name", "delete", "__proto__", "a-b", "1st", "Größe", "", `"`, `\`, "*/ alert(1) /*", "**/", "*\\/", "//", "`${x}`", "\n", "\r\n", "\u2028",
	"\xff", "\x00", "a.b", "Page_example.com_app_todos.Todo", "constructor", "𝒳", "$&", "ª", "²",
}

// tokens matches the comments, strings and names of TypeScript.
var tokens = regexp.MustCompile(`(?s)/\*.*?\*/|//[^\n]*|"(?:[^"\\\n\r\x{2028}\x{2029}]|\\.)*"|[\pL\pN_$]+|\s+`)

// skeleton is the code of src without its comments, and with x for each name and string.
func skeleton(src string) string {
	src = strings.ReplaceAll(src, `["__proto__"]`, "x")
	return tokens.ReplaceAllStringFunc(src, func(token string) string {
		switch {
		case strings.HasPrefix(token, "/"), strings.TrimSpace(token) == "":
			return ""
		}
		return "x"
	})
}

// named is a manifest with name everywhere the app chooses a name, and text in its comments.
func named(name, text string) *manifest.Manifest {
	field := func() *manifest.Schema {
		return &manifest.Schema{Type: "string", Description: text, Example: text, Enum: []string{name}}
	}
	object := func() *manifest.Schema {
		return &manifest.Schema{Type: "object", Properties: map[string]*manifest.Schema{name: field()}, Required: []string{name}}
	}
	return &manifest.Manifest{
		Revision: manifest.Revision,
		Commands: []*manifest.Command{{
			Func: "x/pkg.F", At: "a.go:1", OperationID: name, Summary: text, Description: text,
			Bindings: map[string]manifest.Binding{"http": {Method: "POST", Address: "/x/" + name}},
			Inputs:   map[string]*manifest.Input{"http": {Schema: object(), Locations: map[string]string{name: "query=" + name}}},
			Output:   &manifest.Output{Schema: &manifest.Schema{Ref: "#/$defs/" + name}},
			Errors:   map[string][]*manifest.Error{"http": {{Code: name, Schema: object()}}},
		}},
		Defs: map[string]*manifest.Schema{name: object()},
	}
}

// FuzzGenerate checks that no name or comment of an app becomes code of the client.
func FuzzGenerate(f *testing.F) {
	for _, s := range hostile {
		f.Add(s, s)
	}
	want, err := tsclient.Generate(named("name", "text"))
	if err != nil {
		f.Fatal(err)
	}
	f.Fuzz(func(t *testing.T, name, text string) {
		got, err := tsclient.Generate(named(name, text))
		if err != nil {
			t.Fatal(err)
		}
		if name == "" { // no OperationID, and so the function's name
			return
		}
		if g, w := skeleton(string(got)), skeleton(string(want)); g != w {
			t.Fatalf("name %q, text %q changed the code:\n%s", name, text, got)
		}
	})
}
