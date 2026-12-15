package manifest

import (
	"slices"
	"strings"
	"testing"
)

func obj(required []string, props map[string]*Schema) *Schema {
	return &Schema{Type: "object", Properties: props, Required: required}
}

func str() *Schema { return &Schema{Type: "string"} }

func todoManifest() *Manifest {
	return &Manifest{
		SchemaVersion: SchemaVersion,
		Commands: []*Command{{
			ID: "todos.Create", Func: "todos.Create", At: "todos/create.go:10",
			Bindings: map[string]Binding{
				"http": {Method: "POST", Address: "/todos"},
				"cli":  {Address: "todo create"},
				"cron": {Address: "@every 1h"},
				"grpc": {Address: "todo.v1.Todos/Create"},
			},
			Inputs: map[string]*Input{
				"http": {Schema: obj([]string{"title"}, map[string]*Schema{"title": str(), "tags": {Type: "array", Items: str()},
					"address": {OneOf: []*Schema{obj([]string{"street"}, map[string]*Schema{"street": str()}), {Type: "null"}}}}), Outside: []Outside{{Kind: "header", Name: "X-Source"}}},
				"grpc": {Schema: obj([]string{"title"}, map[string]*Schema{"title": str()}), Locations: map[string]string{"title": "field=1"}},
				"cli":  {Schema: obj([]string{"title"}, map[string]*Schema{"title": str()}), Outside: []Outside{{Kind: "flag", Name: "dry-run"}}},
				"call": {Schema: obj(nil, nil)},
			},
			Output: &Output{Schema: &Schema{Ref: "#/$defs/Todo"}},
		}},
		Events: []*Event{{Name: "todo.created", Payload: &Schema{Ref: "#/$defs/Todo"}, Subscribe: "auth.Sub"}},
		Defs: map[string]*Schema{
			"Todo": obj([]string{"id", "title"}, map[string]*Schema{
				"id": str(), "title": str(), "state": {Type: "string", Enum: []string{"open", "done"}},
			}),
		},
	}
}

func TestDiff(t *testing.T) {
	cmd := func(m *Manifest) *Command { return m.Commands[0] }
	for _, tc := range []struct {
		name   string
		change func(m *Manifest)
		want   []string // "kind channel binding path: message" substrings, all of them
	}{
		{"same", func(*Manifest) {}, nil},
		{"positions, order, docs and renames are ignored", func(m *Manifest) {
			c := cmd(m)
			c.ID, c.Func, c.At, c.Summary = "todos.New", "todos.New", "x.go:1", "now documented"
			m.Defs["Todo"].Description = "a todo"
			m.Commands = append([]*Command{{ID: "a", Bindings: map[string]Binding{}}}, m.Commands...)
		}, nil},
		{"middleware and resolvers are ignored", func(m *Manifest) {
			cmd(m).Inputs["http"].Steps = []Step{{Kind: "with", Func: "auth.Require", At: "routes.go:3"}, {Kind: "resolver", Ext: "user", Type: "auth.User", At: "main.go:9"}}
		}, nil},
		{"a renamed $def with the same shape", func(m *Manifest) {
			m.Defs["Item"] = m.Defs["Todo"]
			delete(m.Defs, "Todo")
			cmd(m).Output.Schema.Ref = "#/$defs/Item"
			m.Events[0].Payload = &Schema{Ref: "#/$defs/Item"}
		}, nil},
		{"removed binding", func(m *Manifest) {
			b := cmd(m).Bindings["http"]
			b.Address = "/v2/todos"
			cmd(m).Bindings["http"] = b
		}, []string{"breaking http POST /todos: removed", "compatible http POST /v2/todos: added"}},
		{"new required input", func(m *Manifest) {
			s := cmd(m).Inputs["http"].Schema
			s.Properties["owner"] = str()
			s.Required = append(s.Required, "owner")
		}, []string{"breaking http POST /todos: input.owner: new required input"}},
		{"now required, new optional", func(m *Manifest) {
			s := cmd(m).Inputs["http"].Schema
			s.Required = append(s.Required, "tags")
			s.Properties["note"] = str()
		}, []string{"breaking http POST /todos: input.tags: now required", "compatible http POST /todos: input.note: new optional input"}},
		{"removed input and flag", func(m *Manifest) {
			delete(cmd(m).Inputs["http"].Schema.Properties, "tags")
			cmd(m).Inputs["cli"].Outside = nil
		}, []string{"breaking http POST /todos: input.tags: removed", `breaking cli todo create: input: no longer reads flag "dry-run"`}},
		{"input type and enum", func(m *Manifest) {
			s := cmd(m).Inputs["http"].Schema
			s.Properties["title"] = &Schema{Type: "integer"}
			s.Properties["tags"].Items = &Schema{Type: "string", Enum: []string{"a"}}
		}, []string{"unsupported http POST /todos: input.title: type changed from string to integer", "unsupported http POST /todos: input.tags[]: enum changed"}},
		{"output fields", func(m *Manifest) {
			td := m.Defs["Todo"]
			delete(td.Properties, "title")
			td.Properties["due"] = str()
			td.Properties["state"].Enum = []string{"open", "done", "archived"}
		}, []string{
			"breaking http POST /todos: output.title: removed",
			"compatible http POST /todos: output.due: added",
			"unsupported http POST /todos: output.state: enum changed",
			"breaking event todo.created: payload.title: removed",
		}},
		{"output enum narrowed is compatible", func(m *Manifest) {
			m.Defs["Todo"].Properties["state"].Enum = []string{"open"}
		}, []string{"compatible http POST /todos: output.state: enum changed"}},
		{"schedule and call view", func(m *Manifest) {
			cmd(m).Bindings["cron"] = Binding{Address: "@daily"}
			cmd(m).Inputs["call"].Schema.Properties = map[string]*Schema{"x": str()}
			cmd(m).Inputs["call"].Schema.Required = []string{"x"}
		}, []string{"compatible cron @every 1h: schedule removed", "compatible cron @daily: schedule added"}},
		{"stream", func(m *Manifest) { cmd(m).Stream = true }, []string{"breaking http POST /todos: stream changed"}},
		{"raw", func(m *Manifest) { cmd(m).Raw = true }, []string{"unsupported http POST /todos: raw handler changed"}},
		{"events", func(m *Manifest) {
			m.Events[0].Name = "todo.added"
		}, []string{"breaking event todo.created: removed", "compatible event todo.added: added"}},
		{"a renamed recursive $def", func(m *Manifest) {
			m.Defs["Item"] = m.Defs["Todo"]
			delete(m.Defs, "Todo")
			m.Defs["Item"].Properties["parent"] = &Schema{Ref: "#/$defs/Item"}
			cmd(m).Output.Schema.Ref = "#/$defs/Item"
			m.Events[0].Payload = &Schema{Ref: "#/$defs/Item"}
		}, nil},
		{"recursive types", func(m *Manifest) {
			m.Defs["Todo"].Properties["parent"] = &Schema{Ref: "#/$defs/Todo"}
		}, []string{"compatible http POST /todos: output.parent: added"}},
		{"schemaVersion", func(m *Manifest) { m.SchemaVersion = 2 }, []string{"unsupported schemaVersion 1 and 2"}},
		{"inside a nullable field", func(m *Manifest) {
			s := cmd(m).Inputs["http"].Schema
			s.Properties["address"] = &Schema{OneOf: []*Schema{obj([]string{"street", "zip"}, map[string]*Schema{"street": str(), "zip": str()}), {Type: "null"}}}
		}, []string{"breaking http POST /todos: input.address.zip: new required input"}},
		{"nullable field becomes another union", func(m *Manifest) {
			cmd(m).Inputs["http"].Schema.Properties["address"] = &Schema{OneOf: []*Schema{str()}}
		}, []string{"unsupported http POST /todos: input.address: oneOf changed from 2 to 1"}},
		{"new required header", func(m *Manifest) {
			in := cmd(m).Inputs["http"]
			in.Outside = append(in.Outside, Outside{Kind: "header", Name: "X-Token", Required: true}, Outside{Kind: "header", Name: "X-Trace"})
		}, []string{`breaking http POST /todos: input: new required header "X-Token"`, `compatible http POST /todos: input: now also reads header "X-Trace"`}},
		{"header now required, renamed in case only", func(m *Manifest) {
			cmd(m).Inputs["http"].Outside = []Outside{{Kind: "header", Name: "x-source", Required: true}}
		}, []string{`breaking http POST /todos: input: header "x-source" is now required`}},
		{"removed header", func(m *Manifest) {
			cmd(m).Inputs["http"].Outside = nil
		}, []string{`compatible http POST /todos: input: no longer reads header "X-Source"`}},
		{"moved input", func(m *Manifest) {
			cmd(m).Inputs["http"].Locations = map[string]string{"title": "query"}
			cmd(m).Inputs["grpc"].Locations = map[string]string{"title": "field=3"}
		}, []string{
			"breaking http POST /todos: input.title: read from query instead of the default place",
			"breaking grpc todo.v1.Todos/Create: input.title: read from field=3 instead of field=1",
		}},
		{"a $ref to a missing $def", func(m *Manifest) { delete(m.Defs, "Todo") }, []string{"unsupported http POST /todos: output: #/$defs/Todo names no $def"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			old, cur := todoManifest(), todoManifest()
			if tc.name == "a renamed recursive $def" {
				old.Defs["Todo"].Properties["parent"] = &Schema{Ref: "#/$defs/Todo"}
			}
			if tc.name == "recursive types" {
				old.Defs["Todo"].Properties["parent"] = &Schema{Ref: "#/$defs/Todo"}
				delete(cur.Defs["Todo"].Properties, "parent")
				old, cur = cur, old
			}
			tc.change(cur)
			r := Diff(old, cur)
			var got []string
			for _, c := range r.Changes {
				got = append(got, string(c.Kind)+" "+c.String())
			}
			for _, w := range tc.want {
				if !slices.ContainsFunc(got, func(g string) bool { return strings.HasPrefix(g, w) }) {
					t.Errorf("missing %q in\n%s", w, strings.Join(got, "\n"))
				}
			}
			if len(tc.want) == 0 && len(got) > 0 {
				t.Errorf("want no changes, got\n%s", strings.Join(got, "\n"))
			}
			if !slices.IsSortedFunc(r.Changes, func(a, b Change) int {
				return strings.Compare(a.Channel+"\x00"+a.Binding+"\x00"+a.Path, b.Channel+"\x00"+b.Binding+"\x00"+b.Path)
			}) {
				t.Error("changes are not sorted")
			}
		})
	}
}

func TestDecodeRejectsNullEntries(t *testing.T) {
	for _, doc := range []string{
		`{"schemaVersion": 1, "commands": [null]}`,
		`{"schemaVersion": 1, "events": [null]}`,
	} {
		if _, err := Decode(strings.NewReader(doc)); err == nil || !strings.Contains(err.Error(), "null") {
			t.Errorf("Decode(%s) = %v", doc, err)
		}
	}
}
