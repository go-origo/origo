package provider

import (
	"encoding/json/v2"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/go-origo/origo/core"
)

// limits are the keywords that the structured output of a provider can refuse. They move to
// the description, where the model still reads them, and origo checks the answer.
var limits = []string{
	"minimum", "maximum", "exclusiveMinimum", "exclusiveMaximum", "multipleOf",
	"minLength", "maxLength", "minItems", "maxItems", "uniqueItems", "pattern", "format",
	"contentMediaType", "contentEncoding", "example", "examples",
}

// OutputSchema rewrites s to the part of JSON Schema that structured output accepts
// everywhere: closed objects, anyOf and no limits. strict reports whether it is within what
// OpenAI enforces too, which has no optional fields and no maps.
func OutputSchema(s *core.Schema) (schema map[string]any, strict bool, err error) {
	data, err := json.Marshal(s)
	if err != nil {
		return nil, false, err
	}
	if err := json.Unmarshal(data, &schema); err != nil {
		return nil, false, err
	}
	return schema, closeObjects(schema), nil
}

func closeObjects(node map[string]any) bool {
	// A node that allows anything, such as an any field, is not within it.
	strict := slices.ContainsFunc([]string{"type", "$ref", "anyOf", "oneOf", "enum", "const"}, func(key string) bool { _, ok := node[key]; return ok })
	var hints []string
	for _, key := range limits {
		if v, ok := node[key]; ok {
			hints = append(hints, fmt.Sprintf("%s: %v", key, v))
			delete(node, key)
		}
	}
	if len(hints) > 0 {
		text, _ := node["description"].(string)
		node["description"] = strings.TrimSpace(text + " (" + strings.Join(hints, ", ") + ")")
	}
	if one, ok := node["oneOf"]; ok {
		delete(node, "oneOf")
		node["anyOf"] = one
	}
	if node["type"] == "object" {
		if _, isMap := node["additionalProperties"]; isMap {
			strict = false
		} else {
			node["additionalProperties"] = false
		}
		props, _ := node["properties"].(map[string]any)
		required, _ := node["required"].([]any)
		if len(required) != len(props) {
			strict = false
		}
	}
	for _, key := range []string{"properties", "$defs"} {
		children, _ := node[key].(map[string]any)
		for _, name := range slices.Sorted(maps.Keys(children)) {
			if child, ok := children[name].(map[string]any); ok && !closeObjects(child) {
				strict = false
			}
		}
	}
	for _, key := range []string{"items", "additionalProperties"} {
		if child, ok := node[key].(map[string]any); ok && !closeObjects(child) {
			strict = false
		}
	}
	branches, _ := node["anyOf"].([]any)
	for _, b := range branches {
		if child, ok := b.(map[string]any); ok && !closeObjects(child) {
			strict = false
		}
	}
	return strict
}
