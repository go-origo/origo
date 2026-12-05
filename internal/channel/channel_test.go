package channel

import (
	"reflect"
	"testing"
	"time"
)

func TestTags(t *testing.T) {
	for _, tc := range []struct {
		tag           reflect.StructTag
		ch, kind, val string
		tagged, outer bool
	}{
		{`json:"id"`, "http", "", "", false, false},
		{`http:"path=id"`, "http", "path", "id", true, false},
		{`http:"body"`, "http", "body", "", true, false},
		{`ws:"cookie=session"`, "ws", "cookie", "session", true, true},
		{`grpc:"header=X-Token"`, "grpc", "header", "X-Token", true, true},
		{`cli:"flag=very-long"`, "cli", "flag", "very-long", true, true},
	} {
		kind, val, ok := Tag(tc.tag, tc.ch)
		if kind != tc.kind || val != tc.val || ok != tc.tagged || Tagged(tc.tag) != tc.tagged || IsOutside(tc.tag) != tc.outer {
			t.Errorf("%s: Tag = %q, %q, %t, Tagged = %t, IsOutside = %t", tc.tag, kind, val, ok, Tagged(tc.tag), IsOutside(tc.tag))
		}
		if err := Check(tc.tag, Input); err != nil {
			t.Errorf("%s: Check(Input) = %v", tc.tag, err)
		}
	}
	for _, tc := range []struct {
		tag reflect.StructTag
		use Use
	}{
		{`http:"query=q"`, Output},
		{`http:"status=400"`, Output},
		{`http:"status=200"`, ErrorStatus},
		{`http:"status=201,201"`, Output},
		{`http:"body=name"`, Input},
		{`mcp:"header="`, Input},
		{`grpc:"field=19000"`, Output},
		{`cli:"flag=1"`, Input},
		{`header:"Host"`, Input},
	} {
		if err := Check(tc.tag, tc.use); err == nil {
			t.Errorf("Check(%s, %d) succeeded", tc.tag, tc.use)
		}
	}
}

func TestPathParam(t *testing.T) {
	for _, tc := range []struct {
		segment, name string
		wild, ok      bool
	}{
		{"{id}", "id", false, true},
		{"{_σ1...}", "_σ1", true, true},
		{"plain", "", false, false},
		{"{...}", "", false, false},
		{"{1id}", "", false, false},
		{"{a-b}", "", false, false},
	} {
		name, wild, ok := PathParam(tc.segment)
		if name != tc.name || wild != tc.wild || ok != tc.ok {
			t.Errorf("PathParam(%q) = %q, %t, %t", tc.segment, name, wild, ok)
		}
	}
}

func TestDurationJSON(t *testing.T) {
	const want = time.Second + 250*time.Millisecond
	data, err := MarshalJSON(want)
	if err != nil || string(data) != `"1.25s"` {
		t.Fatalf("MarshalJSON = %q, %v", data, err)
	}
	var got time.Duration
	if err := UnmarshalJSON(data, &got); err != nil || got != want {
		t.Fatalf("UnmarshalJSON = %v, %v", got, err)
	}
	if err := UnmarshalJSON([]byte("1250"), &got); err == nil {
		t.Fatal("UnmarshalJSON accepted a numeric duration")
	}
	if err := UnmarshalJSON([]byte("null"), &got); err != nil || got != 0 {
		t.Fatalf("UnmarshalJSON(null) = %v, %v", got, err)
	}
}
