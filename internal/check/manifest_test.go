package check

import (
	"testing"

	"github.com/go-origo/origo/internal/manifest"
)

func TestManifest(t *testing.T) {
	m := &manifest.Manifest{Commands: []*manifest.Command{
		{ID: "a", At: "routes.go:10", Bindings: map[string]manifest.Binding{"mcp": {Address: "todo_create"}, "http": {Method: "POST", Address: "/todos"}}},
		{ID: "b", At: "routes.go:20", Summary: "List", Bindings: map[string]manifest.Binding{"mcp": {Address: "todo_list"}, "http": {Method: "GET", Address: "/todos"}}},
		{ID: "c", At: "routes.go:30", Description: "Only a description", Bindings: map[string]manifest.Binding{"mcp": {Address: "x"}, "http": {Method: "GET", Address: "/x"}}},
		{ID: "d", At: "routes.go:40", Raw: true, Bindings: map[string]manifest.Binding{"http": {Method: "GET", Address: "/raw"}}},
		{ID: "e", At: "routes.go:50", Bindings: map[string]manifest.Binding{"cli": {Address: "quiet"}}},
	}}
	var got []string
	for _, d := range Manifest(m) {
		if d.Severity != SeverityWarning {
			t.Errorf("%+v is not a warning", d)
		}
		got = append(got, d.Code+"@"+d.String())
	}
	want := []string{
		CodeMCPDescription + `@routes.go:10: MCP tool "todo_create" has no description, so models cannot tell when to call it: add Doc(core.Doc{Summary: ...})`,
		CodeHTTPSummary + `@routes.go:10: HTTP operation "POST /todos" has no summary in the OpenAPI document: add Doc(core.Doc{Summary: ...})`,
		CodeHTTPSummary + `@routes.go:30: HTTP operation "GET /x" has no summary in the OpenAPI document: add Doc(core.Doc{Summary: ...})`,
	}
	if len(got) != len(want) {
		t.Fatalf("got %q", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("got %q, want %q", got[i], want[i])
		}
	}
}
