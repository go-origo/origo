package core_test

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-origo/origo/cli"
	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/boot"
	"github.com/go-origo/origo/mcp"
	"github.com/go-origo/origo/web"
)

type editTodo struct {
	ID    int                           `json:"id"`
	Title core.Sometimes[string]        `json:"title" validate:"required,max=5"`
	Note  core.Sometimes[*string]       `json:"note"`
	Done  core.Sometimes[bool]          `json:"done"`
	Limit core.Sometimes[int]           `json:"limit" http:"query=limit" validate:"min=1"`
	Wait  core.Sometimes[time.Duration] `json:"wait"`
	Where core.Sometimes[place]         `json:"where"`
}

type place struct {
	City string `json:"city" validate:"required"`
}

// seen is the input a command received, rendered so tests can compare it.
func (in editTodo) seen() string {
	note := "absent"
	if v, ok := in.Note.Get(); ok {
		note = "nil"
		if v != nil {
			note = fmt.Sprintf("%q", *v)
		}
	}
	part := func(present bool, v any) string {
		if !present {
			return "absent"
		}
		return fmt.Sprintf("%v", v)
	}
	return fmt.Sprintf("title=%s note=%s done=%s limit=%s wait=%s where=%s",
		part(in.Title.Present, fmt.Sprintf("%q", in.Title.Value)), note,
		part(in.Done.Present, in.Done.Value), part(in.Limit.Present, in.Limit.Value),
		part(in.Wait.Present, in.Wait.Value), part(in.Where.Present, in.Where.Value.City))
}

type editApp struct {
	app  *core.App
	cli  *bytes.Buffer
	mu   sync.Mutex
	last string
}

func newEditApp(t *testing.T) *editApp {
	t.Helper()
	e := &editApp{cli: &bytes.Buffer{}}
	e.app = boot.New(core.App{}, web.New(web.Config{}), cli.New(cli.Config{Out: e.cli}), mcp.New(mcp.Config{}))
	e.app.HTTP("PATCH /todos/{id}").CLI("edit").MCP("edit").Command(func(_ context.Context, in editTodo) (struct{}, core.NoErrors) {
		e.mu.Lock()
		e.last = in.seen()
		e.mu.Unlock()
		return struct{}{}, nil
	})
	if err := e.app.Build(); err != nil {
		t.Fatal(err)
	}
	return e
}

func (e *editApp) got() string {
	e.mu.Lock()
	defer e.mu.Unlock()
	last := e.last
	e.last = ""
	return last
}

func TestSometimesHTTP(t *testing.T) {
	e := newEditApp(t)
	h, err := web.Handler(e.app)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, target, body string
		status             int
		want               string
	}{
		{"empty body", "/todos/1", `{}`, 200, "title=absent note=absent done=absent limit=absent wait=absent where=absent"},
		{"values", "/todos/1", `{"title":"Milk","note":"x","done":false,"wait":"2s","where":{"city":"Rome"}}`, 200,
			`title="Milk" note="x" done=false limit=absent wait=2s where=Rome`},
		{"null pointer", "/todos/1", `{"note":null}`, 200, "title=absent note=nil done=absent limit=absent wait=absent where=absent"},
		{"query", "/todos/1?limit=7", `{}`, 200, "title=absent note=absent done=absent limit=7 wait=absent where=absent"},
		{"required when sent", "/todos/1", `{"title":""}`, 400, ""},
		{"null counts as sent", "/todos/1", `{"title":null}`, 400, ""},
		{"rules run when sent", "/todos/1", `{"title":"too long"}`, 400, ""},
		{"min when sent", "/todos/1?limit=0", `{}`, 400, ""},
		{"nested rules when sent", "/todos/1", `{"where":{}}`, 400, ""},
		{"wrong type", "/todos/1", `{"done":"yes"}`, 400, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPatch, tc.target, strings.NewReader(tc.body))
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != tc.status {
				t.Fatalf("status = %d, want %d: %s", rec.Code, tc.status, rec.Body)
			}
			if got := e.got(); got != tc.want {
				t.Fatalf("input = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestSometimesCLI(t *testing.T) {
	e := newEditApp(t)
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"edit", "--id", "1"}, "title=absent note=absent done=absent limit=absent wait=absent where=absent"},
		{[]string{"edit", "--id", "1", "--title", "Milk", "--done", "--limit", "2", "--wait", "1m"},
			`title="Milk" note=absent done=true limit=2 wait=1m0s where=absent`},
		{[]string{"edit", "--id", "1", "--done=false"}, "title=absent note=absent done=false limit=absent wait=absent where=absent"},
		{[]string{"edit", "--id", "1", "--where", `{"city":"Rome"}`}, "title=absent note=absent done=absent limit=absent wait=absent where=Rome"},
	} {
		if err := e.app.Exec(t.Context(), tc.args...); err != nil {
			t.Fatalf("%v: %v", tc.args, err)
		}
		if got := e.got(); got != tc.want {
			t.Fatalf("%v: input = %q, want %q", tc.args, got, tc.want)
		}
	}
	if err := e.app.Exec(t.Context(), "edit", "--id", "1", "--title", ""); err == nil {
		t.Fatal("empty --title passed validation")
	}
}

func TestSometimesMCP(t *testing.T) {
	e := newEditApp(t)
	h, err := mcp.Handler(e.app)
	if err != nil {
		t.Fatal(err)
	}
	call := func(args string) string {
		body := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"edit","arguments":` + args + `}}`
		req := httptest.NewRequest(http.MethodPost, "http://localhost/mcp", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Body.String()
	}
	if out := call(`{"id":1}`); strings.Contains(out, `"isError":true`) || !strings.Contains(out, `"result"`) {
		t.Fatalf("absent fields: %s", out)
	}
	if got, want := e.got(), "title=absent note=absent done=absent limit=absent wait=absent where=absent"; got != want {
		t.Fatalf("input = %q, want %q", got, want)
	}
	if out := call(`{"id":1,"title":"Milk","note":null}`); strings.Contains(out, `"isError":true`) {
		t.Fatalf("values: %s", out)
	}
	if got, want := e.got(), `title="Milk" note=nil done=absent limit=absent wait=absent where=absent`; got != want {
		t.Fatalf("input = %q, want %q", got, want)
	}
	if out := call(`{"id":1,"title":""}`); !strings.Contains(out, `"isError":true`) {
		t.Fatalf("empty title passed validation: %s", out)
	}
}

func TestSometimesCall(t *testing.T) {
	var got string
	app := boot.New(core.App{})
	cmd := app.Command(func(_ context.Context, in editTodo) (struct{}, core.NoErrors) {
		got = in.seen()
		return struct{}{}, nil
	})
	if err := app.Build(); err != nil {
		t.Fatal(err)
	}
	if _, err := cmd.Call(t.Context(), editTodo{Title: core.Some("Milk")}); err != nil {
		t.Fatal(err)
	}
	if want := `title="Milk" note=absent done=absent limit=absent wait=absent where=absent`; got != want {
		t.Fatalf("input = %q, want %q", got, want)
	}
	if _, err := cmd.Call(t.Context(), editTodo{Title: core.Some("")}); err == nil {
		t.Fatal("empty title passed validation")
	}
}

func TestSometimesSchema(t *testing.T) {
	e := newEditApp(t)
	spec, err := web.Spec(e.app)
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Paths map[string]map[string]struct {
			Parameters []struct {
				Name     string         `json:"name"`
				Required bool           `json:"required"`
				Schema   map[string]any `json:"schema"`
			} `json:"parameters"`
			RequestBody struct {
				Content map[string]struct {
					Schema struct {
						Required   []string                  `json:"required"`
						Properties map[string]map[string]any `json:"properties"`
					} `json:"schema"`
				} `json:"content"`
			} `json:"requestBody"`
		} `json:"paths"`
	}
	if err := json.Unmarshal(spec, &doc); err != nil {
		t.Fatal(err)
	}
	op := doc.Paths["/todos/{id}"]["patch"]
	body := op.RequestBody.Content["application/json"].Schema
	if len(body.Required) != 0 {
		t.Fatalf("required = %v, want none", body.Required)
	}
	if p := body.Properties["title"]; p["type"] != "string" || p["maxLength"] != float64(5) {
		t.Fatalf("title schema = %v", p)
	}
	if p := body.Properties["done"]; p["type"] != "boolean" {
		t.Fatalf("done schema = %v", p)
	}
	for _, p := range op.Parameters {
		if p.Name == "limit" && (p.Required || p.Schema["type"] != "integer" || p.Schema["minimum"] != float64(1)) {
			t.Fatalf("limit parameter = %+v", p)
		}
	}
}

func TestSometimesOutputOmitzero(t *testing.T) {
	type out struct {
		A core.Sometimes[int] `json:"a,omitzero"`
		B core.Sometimes[int] `json:"b,omitzero"`
		C core.Sometimes[int] `json:"c"`
	}
	b, err := json.Marshal(out{A: core.Some(0)})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := string(b), `{"a":0,"c":null}`; got != want {
		t.Fatalf("json = %s, want %s", got, want)
	}
}

func TestSometimesBuildErrors(t *testing.T) {
	for name, f := range map[string]any{
		"pointer": func(context.Context, struct {
			A *core.Sometimes[int] `json:"a"`
		}) (struct{}, core.NoErrors) {
			return struct{}{}, nil
		},
		"slice": func(context.Context, struct {
			A []core.Sometimes[int] `json:"a"`
		}) (struct{}, core.NoErrors) {
			return struct{}{}, nil
		},
		"map": func(context.Context, struct {
			A map[string]core.Sometimes[int] `json:"a"`
		}) (struct{}, core.NoErrors) {
			return struct{}{}, nil
		},
	} {
		t.Run(name, func(t *testing.T) {
			app := boot.New(core.App{}, web.New(web.Config{}))
			switch f := f.(type) {
			case func(context.Context, struct {
				A *core.Sometimes[int] `json:"a"`
			}) (struct{}, core.NoErrors):
				app.HTTP("POST /x").Command(f)
			case func(context.Context, struct {
				A []core.Sometimes[int] `json:"a"`
			}) (struct{}, core.NoErrors):
				app.HTTP("POST /x").Command(f)
			case func(context.Context, struct {
				A map[string]core.Sometimes[int] `json:"a"`
			}) (struct{}, core.NoErrors):
				app.HTTP("POST /x").Command(f)
			}
			if err := app.Build(); err == nil || !strings.Contains(err.Error(), "Sometimes") {
				t.Fatalf("Build = %v, want a Sometimes error", err)
			}
		})
	}
}

type embeddedTitle struct {
	core.Sometimes[string]
}

type embeddedTitlePtr struct {
	*core.Sometimes[string]
}

func TestSometimesEmbeddedIsRejected(t *testing.T) {
	for name, register := range map[string]func(*core.App){
		"top-level value": func(a *core.App) {
			a.HTTP("POST /x").Command(func(context.Context, struct {
				core.Sometimes[string]
				ID int `json:"id"`
			}) (struct{}, core.NoErrors) {
				return struct{}{}, nil
			})
		},
		"nested value": func(a *core.App) {
			a.HTTP("POST /x").Command(func(context.Context, struct {
				Title embeddedTitle `json:"title"`
			}) (struct{}, core.NoErrors) {
				return struct{}{}, nil
			})
		},
		"nested pointer": func(a *core.App) {
			a.HTTP("POST /x").Command(func(context.Context, struct {
				Title embeddedTitlePtr `json:"title"`
			}) (struct{}, core.NoErrors) {
				return struct{}{}, nil
			})
		},
	} {
		t.Run(name, func(t *testing.T) {
			app := boot.New(core.App{}, web.New(web.Config{}))
			register(app)
			if err := app.Build(); err == nil || !strings.Contains(err.Error(), "can't be embedded") {
				t.Fatalf("Build = %v, want an embedding error", err)
			}
		})
	}
}

func TestSometimesMapKeyIsRejected(t *testing.T) {
	app := boot.New(core.App{}, web.New(web.Config{}))
	app.HTTP("POST /x").Command(func(context.Context, struct {
		A map[core.Sometimes[string]]int `json:"a"`
	}) (struct{}, core.NoErrors) {
		return struct{}{}, nil
	})
	if err := app.Build(); err == nil || !strings.Contains(err.Error(), "Sometimes") {
		t.Fatalf("Build = %v, want a Sometimes error", err)
	}
}

func TestSometimesElemIsExact(t *testing.T) {
	for _, tc := range []struct {
		typ  any
		want bool
	}{
		{core.Sometimes[string]{}, true},
		{core.Sometimes[*int]{}, true},
		{embeddedTitle{}, false},
		{embeddedTitlePtr{}, false},
		{struct{ Value, Present int }{}, false},
	} {
		if _, got := core.SometimesElem(reflect.TypeOf(tc.typ)); got != tc.want {
			t.Errorf("SometimesElem(%T) = %v, want %v", tc.typ, got, tc.want)
		}
	}
}

func TestSometimesNullableSchema(t *testing.T) {
	e := newEditApp(t)
	spec, err := web.Spec(e.app)
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Paths map[string]map[string]struct {
			RequestBody struct {
				Content map[string]struct {
					Schema struct {
						Properties map[string]struct {
							Type  string           `json:"type"`
							OneOf []map[string]any `json:"oneOf"`
						} `json:"properties"`
					} `json:"schema"`
				} `json:"content"`
			} `json:"requestBody"`
		} `json:"paths"`
	}
	if err := json.Unmarshal(spec, &doc); err != nil {
		t.Fatal(err)
	}
	props := doc.Paths["/todos/{id}"]["patch"].RequestBody.Content["application/json"].Schema.Properties
	note := props["note"]
	if len(note.OneOf) != 2 || note.OneOf[0]["type"] != "string" || note.OneOf[1]["type"] != "null" {
		t.Fatalf("note (Sometimes[*string]) schema = %+v, want oneOf string|null", note)
	}
	if title := props["title"]; title.Type != "string" || title.OneOf != nil {
		t.Fatalf("title (Sometimes[string]) schema = %+v, want plain string", title)
	}
}
