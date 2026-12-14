package manifest

import (
	"slices"
	"testing"
)

func sample() *Manifest {
	return &Manifest{SchemaVersion: SchemaVersion, Commands: []*Command{
		{ID: "example.com/app/todos.Service.Create", Func: "example.com/app/todos.Service.Create", Bindings: map[string]Binding{
			"http": {Method: "POST", Address: "/todos"}, "cli": {Address: "todo create"}, "mcp": {Address: "todo_create"},
		}},
		{ID: "example.com/app/todos.Service.List", Func: "example.com/app/todos.Service.List", Bindings: map[string]Binding{
			"http": {Method: "GET", Address: "/todos"},
		}},
		{ID: "example.com/app/todos.Service.List#2", Func: "example.com/app/todos.Service.List", Bindings: map[string]Binding{
			"cli": {Address: "todo list"},
		}},
		{ID: "GET /health", At: "routes.go:9", Bindings: map[string]Binding{"http": {Method: "GET", Address: "/health"}}},
	}}
}

func ids(cs []*Command) []string {
	out := make([]string, len(cs))
	for i, c := range cs {
		out[i] = c.ID
	}
	return out
}

func TestFind(t *testing.T) {
	m := sample()
	tests := map[string][]string{
		"example.com/app/todos.Service.List#2": {"example.com/app/todos.Service.List#2"},
		"POST /todos":                          {"example.com/app/todos.Service.Create"},
		"todo_create":                          {"example.com/app/todos.Service.Create"},
		"/todos":                               {"example.com/app/todos.Service.Create", "example.com/app/todos.Service.List"},
		"Service.Create":                       {"example.com/app/todos.Service.Create"},
		"todos.Service.Create":                 {"example.com/app/todos.Service.Create"},
		"List":                                 {"example.com/app/todos.Service.List", "example.com/app/todos.Service.List#2"},
		"GET /health":                          {"GET /health"},
		"todos.Service.List#2":                 {"example.com/app/todos.Service.List#2"},
		"List#2":                               {"example.com/app/todos.Service.List#2"},
		"Missing":                              {},
		"ervice.Create":                        {},
	}
	for ref, want := range tests {
		if got := ids(m.Find(ref)); !slices.Equal(got, want) {
			t.Errorf("Find(%q) = %v, want %v", ref, got, want)
		}
	}
}

func TestFilter(t *testing.T) {
	m := sample()
	f := m.Filter("cli")
	if got := ids(f.Commands); !slices.Equal(got, []string{"example.com/app/todos.Service.Create", "example.com/app/todos.Service.List#2"}) {
		t.Fatalf("Filter(cli) = %v", got)
	}
	m.Commands[0].Inputs = map[string]*Input{"cli": {}, "http": {}}
	f = m.Filter("cli")
	if len(f.Commands[0].Bindings) != 1 || len(f.Commands[0].Inputs) != 1 || len(m.Commands[0].Bindings) != 3 || len(m.Commands[0].Inputs) != 2 {
		t.Fatal("Filter must keep only the channel's binding and leave the manifest unchanged")
	}
}

func TestShortID(t *testing.T) {
	for _, tc := range []struct{ id, fn, want string }{
		{"example.com/app/todos.Service.Create", "example.com/app/todos.Service.Create", "todos.Service.Create"},
		{"example.com/app/todos.Service.List#2", "example.com/app/todos.Service.List", "todos.Service.List#2"},
		{"todos.Create", "todos.Create", "todos.Create"},
		{"GET /todos/{id}", "", "GET /todos/{id}"},
		{"*/5 * * * *", "", "*/5 * * * *"},
		{"todo.v1.Todos/Create", "", "todo.v1.Todos/Create"},
	} {
		if got := ShortID(&Command{ID: tc.id, Func: tc.fn}); got != tc.want {
			t.Errorf("ShortID(%q) = %q, want %q", tc.id, got, tc.want)
		}
	}
}
