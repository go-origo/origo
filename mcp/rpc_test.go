package mcp

import (
	"bytes"
	"encoding/json/jsontext"
	"testing"
)

func TestDiscoveryMatchesResponseEncoder(t *testing.T) {
	s := &Server{
		list:          []byte(`{"tools":[{"name":"a\\b"}]}`),
		resourcesList: []byte(`{"resources":[{"uri":"mem://世界"}]}`),
		promptsList:   []byte(`{"prompts":[{"description":"line\n\"two\""}]}`),
	}
	for method, result := range map[string][]byte{
		"tools/list":     s.list,
		"resources/list": s.resourcesList,
		"prompts/list":   s.promptsList,
	} {
		for _, raw := range []string{
			`1`, `-0`, `-123456789012345678901234`, `""`, `"\u0061"`, `"a\"b\\c\n"`,
			`"😀"`, `"\u2028\u2029"`, `"\ud83d\ude00"`, `1,"extra":true`, `{}`, `1e3`,
		} {
			req := request{Method: method, ID: jsontext.Value(raw)}
			got, _ := s.reply(t.Context(), req, nil, true)
			if want := encode(req.ID, result, nil); !bytes.Equal(got, want) {
				t.Fatalf("%s id %s: got %s, want %s", method, raw, got, want)
			}
		}
	}
}
