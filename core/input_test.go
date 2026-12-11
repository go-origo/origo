package core

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-origo/origo/internal/channel"
)

func TestReadJSONFieldSet(t *testing.T) {
	fields := []Field{{Name: "name"}, {Name: "count"}, {}}
	set := NewFieldSet(fields)
	fields[0].Name = "changed"
	for _, tc := range []struct {
		name, body string
		bad        []string
		invalid    bool
	}{
		{name: "object", body: ` {"name":null,"count":3} `},
		{name: "blank", body: " \n "},
		{name: "empty", body: `{}`},
		{name: "unknown", body: `{"z":0,"Name":1,"":2}`, bad: []string{"", "Name", "z"}},
		{name: "duplicate", body: `{"name":0,"name":1}`, invalid: true},
		{name: "escaped duplicate", body: `{"name":0,"nam\u0065":1}`, invalid: true},
		{name: "nested duplicate", body: `{"name":{"x":1,"x":2}}`, invalid: true},
		{name: "null", body: `null`, invalid: true},
		{name: "array", body: `[]`, invalid: true},
		{name: "number", body: `23`, invalid: true},
		{name: "string", body: `"foo"`, invalid: true},
		{name: "bool", body: `true`, invalid: true},
		{name: "trailing", body: `{} {}`, invalid: true},
		{name: "unterminated", body: `{"name":`, invalid: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			read, err := ReadJSONSet(channel.Key{}, []byte(tc.body), set)
			switch {
			case tc.invalid:
				requireError(t, err, "valid JSON object")
			case tc.bad != nil:
				if got := validationFieldNames(t, err); !slices.Equal(got, tc.bad) {
					t.Fatalf("fields = %q, want %q", got, tc.bad)
				}
			default:
				if err != nil {
					t.Fatal(err)
				}
				raw, found, err := read("name")
				if tc.name == "object" {
					if !found || string(raw.JSON) != "null" || err != nil {
						t.Fatalf("read name = %#v, %v, %v", raw, found, err)
					}
				} else if found || err != nil {
					t.Fatalf("read missing field = %#v, %v, %v", raw, found, err)
				}
			}
		})
	}
}

type inputText string

func (v *inputText) UnmarshalText(text []byte) error {
	if len(text) == 0 {
		return errors.New("empty text")
	}
	*v = inputText(strings.ToUpper(string(text)))
	return nil
}

func TestCompiledInputSourcesAndSetters(t *testing.T) {
	type embedded struct {
		Path string `json:"path" http:"path=rest"`
	}
	type payload struct {
		embedded
		Enabled bool           `json:"enabled"`
		Count   int8           `json:"count"`
		Limit   uint16         `json:"limit"`
		Ratio   float32        `json:"ratio"`
		Delay   *time.Duration `json:"delay" http:"header=X-Delay" cli:"flag=wait" mcp:"header=X-Wait"`
		Tags    []*inputText   `json:"tags"`
		Cookie  string         `http:"cookie=session"`
	}
	app := New(channel.Key{}, App{}, &testChannel{name: "http"}, &testChannel{name: "cli"}, &testChannel{name: "mcp"})
	var decoded payload
	cmd := app.HTTP("GET /files/{rest...}").CLI("files").MCP("files").Command(func(_ context.Context, in payload) (NoOutput, NoErrors) {
		decoded = in
		return NoOutput{}, nil
	})
	requireBuild(t, app)
	text := map[string][]string{
		"path": {"a/b"}, "enabled": {"true"}, "count": {"-12"}, "limit": {"65535"}, "ratio": {"1.25"}, "tags": {"abc", "def"},
	}
	for _, tc := range []struct{ ch, name, kind string }{
		{"http", "X-Delay", "header"}, {"cli", "wait", "flag"}, {"mcp", "X-Wait", "header"},
	} {
		t.Run(tc.ch, func(t *testing.T) {
			read := func(field string) (channel.Raw, bool, error) {
				if field == "delay" {
					t.Error("outside field was read as a normal field")
				}
				values, ok := text[field]
				return channel.Raw{Text: values}, ok, nil
			}
			outside := func(kind, name string) ([]string, bool) {
				switch name {
				case tc.name:
					if kind != tc.kind {
						t.Errorf("source for %q = %s, want %s", name, kind, tc.kind)
					}
					return []string{"1m30s"}, true
				case "session":
					if tc.ch == "http" && kind == "cookie" {
						return []string{"login"}, true
					}
				}
				t.Errorf("unexpected outside source %s %s", kind, name)
				return nil, false
			}
			_, err := cmd.Info().Run(channel.Key{}, t.Context(), tc.ch, channel.Request{Read: read, Outside: outside})
			if err != nil {
				t.Fatal(err)
			}
			in := decoded
			if want := map[string]string{"http": "login"}[tc.ch]; in.Cookie != want || in.Path != "a/b" ||
				!in.Enabled || in.Count != -12 || in.Limit != 65535 || in.Ratio != 1.25 ||
				in.Delay == nil || *in.Delay != 90*time.Second || len(in.Tags) != 2 || *in.Tags[0] != "ABC" || *in.Tags[1] != "DEF" {
				t.Fatalf("decoded %#v", in)
			}

			_, err = cmd.Info().Run(channel.Key{}, t.Context(), tc.ch, channel.Request{
				Read: func(field string) (channel.Raw, bool, error) {
					return channel.Raw{Text: []string{"128"}}, field == "count", nil
				},
				Outside: func(_, name string) ([]string, bool) { return []string{"90"}, name == tc.name },
			})
			if got := validationFieldNames(t, err); !slices.Equal(got, []string{"count", tc.name}) {
				t.Fatalf("invalid fields = %q", got)
			}
			requireError(t, err, "must be a duration such as 1m30s")
		})
	}
}

func TestInputJSONRejectsUnknownNestedMembers(t *testing.T) {
	type input struct {
		Nested struct {
			Delay *time.Duration `json:"delay"`
		} `json:"nested"`
	}
	app := New(channel.Key{}, App{}, &testChannel{name: "http"})
	cmd := app.HTTP("POST /").Command(func(_ context.Context, in input) (input, NoErrors) { return in, nil })
	requireBuild(t, app)
	for _, body := range []string{`{"delay":"2s"}`, `{"delay":"2s","other":1}`, `{"delay":2000}`} {
		out, err := cmd.Info().Run(channel.Key{}, t.Context(), "http", channel.Request{
			Read: func(string) (channel.Raw, bool, error) { return channel.Raw{JSON: []byte(body)}, true, nil },
		})
		if body == `{"delay":"2s"}` {
			if err != nil || *out.(input).Nested.Delay != 2*time.Second {
				t.Fatalf("Run = %#v, %v", out, err)
			}
		} else if got := validationFieldNames(t, err); !slices.Equal(got, []string{"nested"}) {
			t.Fatalf("invalid fields = %q", got)
		}
	}
}

type forgeToken struct {
	ID int `json:"id"`
}

type forgeWrapper struct {
	token *forgeToken
}

func (v *forgeWrapper) UnmarshalText([]byte) error {
	if v.token == nil {
		v.token = new(forgeToken)
	}
	return nil
}

func TestInputRejectsResolverTypesAcrossContainers(t *testing.T) {
	for name, typ := range map[string]reflect.Type{
		"direct":   reflect.TypeFor[forgeToken](),
		"pointer":  reflect.TypeFor[*forgeToken](),
		"slice":    reflect.TypeFor[[]*forgeToken](),
		"array":    reflect.TypeFor[[1]forgeToken](),
		"mapKey":   reflect.TypeFor[map[forgeToken]string](),
		"mapValue": reflect.TypeFor[map[string][]*forgeToken](),
		"optional": reflect.TypeFor[struct {
			User *forgeToken `json:"user"`
		}](),
		"nestedEmbedding": reflect.TypeFor[struct{ forgeToken }](),
		"customReader":    reflect.TypeFor[forgeWrapper](),
	} {
		t.Run(name, func(t *testing.T) {
			app := New(channel.Key{}, App{})
			app.Resolver("token", func(context.Context, NoInput) (forgeToken, NoErrors) { return forgeToken{}, nil })
			input := reflect.StructOf([]reflect.StructField{{Name: "Value", Type: typ, Tag: `json:"value"`}})
			_, err := app.n.compileInput(input, true)
			requireError(t, err, "only a resolver can give it")
		})
	}
	t.Run("top-level embedding", func(t *testing.T) {
		app := New(channel.Key{}, App{})
		app.Resolver("token", func(context.Context, NoInput) (forgeToken, NoErrors) { return forgeToken{}, nil })
		app.Command(func(context.Context, struct{ forgeToken }) (NoOutput, NoErrors) { return NoOutput{}, nil })
		requireError(t, app.Build(), "only a resolver can give it")
	})
}

func TestEmbeddedPointersRejectedAtBuild(t *testing.T) {
	type plain struct{}
	type pointerInput struct{ *plain }
	type nestedInput struct {
		Value pointerInput `json:"value"`
	}
	type pointerFailure struct {
		Invalid[pointerFailure]
		*plain
	}
	t.Run("input", func(t *testing.T) {
		app := New(channel.Key{}, App{})
		app.Command(func(_ context.Context, in pointerInput) (bool, NoErrors) { return in.plain != nil, nil })
		requireError(t, app.Build(), "embedded pointer")
	})
	t.Run("nested input", func(t *testing.T) {
		app := New(channel.Key{}, App{})
		app.Command(func(context.Context, nestedInput) (NoOutput, NoErrors) { return NoOutput{}, nil })
		requireError(t, app.Build(), "embedded pointer")
	})
	t.Run("failure", func(t *testing.T) {
		app := New(channel.Key{}, App{})
		app.Command(func(context.Context, NoInput) (NoOutput, Err[pointerFailure]) {
			return NoOutput{}, pointerFailure{plain: &plain{}}
		})
		requireError(t, app.Build(), "embedded pointer")
	})
}

type sharedTransform struct {
	Word string `json:"word"`
}

func (in *sharedTransform) InTransform(context.Context) error {
	in.Word = strings.TrimSpace(in.Word)
	return nil
}

func TestSharedTransformRejectedInEveryView(t *testing.T) {
	type sharedInput struct {
		Word string `json:"word"`
	}
	type outerToken int
	type outerInput struct {
		Inner outerToken `ext:"inner"`
	}
	type leafToken int
	type exposedInput struct {
		Outer leafToken `ext:"outer"`
	}
	mw := func(ctx context.Context, _ exposedInput, next Next) NoErrors { return next(ctx) }
	for _, ch := range []string{"", "http", "cli", "mcp"} {
		t.Run(ch, func(t *testing.T) {
			app := New(channel.Key{}, App{}, &testChannel{name: "http"}, &testChannel{name: "cli"}, &testChannel{name: "mcp"})
			app.Resolver("inner", func(context.Context, sharedTransform) (outerToken, NoErrors) { return 0, nil })
			app.Resolver("outer", func(context.Context, outerInput) (leafToken, NoErrors) { return 0, nil })
			var cmd *App
			switch ch {
			case "http":
				cmd = app.HTTP("POST /").WithHTTP(mw)
			case "cli":
				cmd = app.CLI("view").WithCLI(mw)
			case "mcp":
				cmd = app.MCP("view").WithMCP(mw)
			default:
				cmd = app.With(mw)
			}
			cmd.Command(func(context.Context, sharedInput) (NoOutput, NoErrors) { return NoOutput{}, nil })
			requireError(t, app.Build(), "use a resolver instead of sharing the field")
		})
	}
	t.Run("same type", func(t *testing.T) {
		app := New(channel.Key{}, App{})
		cmd := app.With(func(ctx context.Context, in sharedTransform, next Next) NoErrors {
			if in.Word != "ok" {
				t.Errorf("middleware word = %q", in.Word)
			}
			return next(ctx)
		}).Command(func(_ context.Context, in sharedTransform) (string, NoErrors) { return in.Word, nil })
		requireBuild(t, app)
		if word, err := cmd.Call(t.Context(), sharedTransform{Word: " ok "}); word != "ok" || err != nil {
			t.Fatalf("Call = %q, %v", word, err)
		}
	})
}

func TestFromCallCopiesTransitiveInputs(t *testing.T) {
	type embedded struct {
		Value int `json:"value"`
	}
	type resolverInput struct {
		embedded
		Offset int `json:"offset"`
	}
	type token struct{ Value int }
	type secured struct {
		embedded
		Token token `ext:"token"`
	}
	type input struct {
		Value int `json:"value"`
	}
	app := New(channel.Key{}, App{})
	app.Resolver("token", func(_ context.Context, in resolverInput) (token, NoErrors) {
		return token{in.Value + in.Offset}, nil
	})
	cmd := app.With(func(ctx context.Context, in secured, next Next) NoErrors {
		if in.Value != 7 || in.Token.Value != 9 {
			t.Errorf("middleware input = %#v", in)
		}
		return next(ctx)
	}).Command(func(_ context.Context, in input) (int, NoErrors) { return in.Value, nil })
	requireBuild(t, app)
	ctx := WithInput(t.Context(), resolverInput{embedded{1}, 2})
	if value, err := cmd.Call(ctx, input{7}); value != 7 || err != nil {
		t.Fatalf("Call = %d, %v", value, err)
	}
}

func TestEmptyInputPlanAndTypedPrivateState(t *testing.T) {
	type private struct {
		Value int `json:"-"`
	}
	app := New(channel.Key{}, App{})
	empty := app.Command(emptyCommand)
	cmd := app.Command(func(_ context.Context, in private) (int, NoErrors) { return in.Value, nil })
	requireBuild(t, app)
	p := empty.Info().input
	if !p.isEmpty {
		t.Fatal("NoInput should use the empty plan")
	}
	if err := (&call{}).fill(t.Context(), nil, p); err != nil {
		t.Fatal(err)
	}
	if value, err := cmd.Call(t.Context(), private{7}); value != 7 || err != nil {
		t.Fatalf("Call = %d, %v", value, err)
	}
}

func TestReadJSONSetOwnsValues(t *testing.T) {
	set := NewFieldSet([]Field{{Name: "name"}, {Name: "name"}, {Name: "count"}})
	data := []byte(`{"nam\u0065":"old","count":42}`)
	read, err := ReadJSONSet(channel.Key{}, data, set)
	if err != nil {
		t.Fatal(err)
	}
	clear(data)
	for _, field := range []struct{ name, want string }{{"name", `"old"`}, {"count", "42"}} {
		value, ok, err := read(field.name)
		if string(value.JSON) != field.want || !ok || err != nil {
			t.Errorf("read(%q) = %s, %t, %v", field.name, value.JSON, ok, err)
		}
	}
}
