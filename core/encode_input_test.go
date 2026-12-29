package core

import (
	"context"
	"reflect"
	"strings"
	"testing"

	"github.com/go-origo/origo/internal/channel"
)

type encodeBase struct {
	Page int `json:"page"`
}

type encodeIn struct {
	encodeBase
	ID    int               `json:"id" validate:"required"`
	Email Sometimes[string] `json:"email"`
	Tags  []string          `json:"tags"`
	Agent string            `http:"header=User-Agent"`
	Hook  func()            `ext:"hook"`
	Sub   []encodeSub       `json:"sub"`
}

type encodeSub struct {
	Name Sometimes[string]  `json:"name,omitempty"`
	Note Sometimes[*string] `json:"note,omitempty"`
}

func TestEncodeInput(t *testing.T) {
	app := New(App{}, &testChannel{name: "queue"})
	app.Resolver("hook", func(context.Context, NoInput) (func(), NoErrors) { return func() {}, nil })
	app.Connect(channel.Key{}, "queue", "jobs.one").Command(func(context.Context, encodeIn) (NoOutput, NoErrors) { return NoOutput{}, nil })
	if err := app.Build(); err != nil {
		t.Fatal(err)
	}
	built, err := app.BuiltApp(channel.Key{})
	if err != nil {
		t.Fatal(err)
	}
	c := built.Commands[0]
	for _, tc := range []struct {
		in   any
		want string
		err  string
	}{
		{in: encodeIn{ID: 1}, want: `{"id":1}`},
		{in: encodeIn{}, want: `{"id":0}`},
		{in: encodeIn{encodeBase: encodeBase{Page: 2}, ID: 1}, want: `{"id":1,"page":2}`},
		{in: encodeIn{ID: 1, Email: Some(""), Tags: []string{}}, want: `{"email":"","id":1,"tags":[]}`},
		{in: encodeIn{ID: 1, Sub: []encodeSub{{Name: Some("a")}, {}}}, want: `{"id":1,"sub":[{"name":"a"},{}]}`},
		{in: encodeIn{ID: 1, Sub: []encodeSub{{Name: Some("")}}}, err: "omitempty leaves out the sent value of Name"},
		{in: encodeIn{ID: 1, Sub: []encodeSub{{Note: Some[*string](nil)}}}, err: "omitempty leaves out the sent value of Note"},
		{in: encodeIn{Hook: func() {}}, err: "Hook, which is set"},
		{in: encodeIn{Agent: "x"}, err: "Agent, which is set"},
		{in: 1, err: "the input is int"},
	} {
		got, err := c.EncodeInput(channel.Key{}, "queue", tc.in)
		if tc.err != "" {
			if err == nil || !strings.Contains(err.Error(), tc.err) {
				t.Errorf("EncodeInput(%+v) = %v, want %q", tc.in, err, tc.err)
			}
		} else if err != nil || string(got) != tc.want {
			t.Errorf("EncodeInput = %s, %v, want %s", got, err, tc.want)
		} else if back, err := c.DecodeInput(channel.Key{}, got); err != nil || !reflect.DeepEqual(back, tc.in) {
			t.Errorf("DecodeInput(%s) = %+v, %v", got, back, err)
		}
	}
	if !c.ReadsJSON("id") || c.ReadsJSON("Hook") {
		t.Error("ReadsJSON is wrong")
	}
}

type encodedNode struct {
	Next *encodedNode
}

func (encodedNode) MarshalJSON() ([]byte, error) { return []byte("{}"), nil }

func TestOmittedSometimesSkipsCustomEncoding(t *testing.T) {
	node := &encodedNode{}
	node.Next = node
	if name := omittedSometimes(reflect.ValueOf(node)); name != "" {
		t.Errorf("unexpected omitted field %q", name)
	}
}
