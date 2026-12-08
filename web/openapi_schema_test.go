package web_test

import (
	"regexp"
	"strconv"
	"strings"
	"testing"
)

func nonEmptyString(v any) string {
	s, ok := v.(string)
	if !ok {
		return ""
	}
	return s
}

func pathOp(t *testing.T, paths map[string]any, path, method string) map[string]any {
	t.Helper()
	item, ok := paths[path].(map[string]any)
	if !ok {
		t.Fatalf("missing path %q", path)
	}
	op, ok := item[method].(map[string]any)
	if !ok {
		t.Fatalf("missing %s on %q", method, path)
	}
	return op
}

func extractPathParams(t *testing.T, pathKey string) map[string]bool {
	t.Helper()
	out := map[string]bool{}
	for seg := range strings.SplitSeq(pathKey, "/") {
		if !strings.ContainsAny(seg, "{}") {
			continue
		}
		if !strings.HasPrefix(seg, "{") || !strings.HasSuffix(seg, "}") || len(seg) <= 2 {
			t.Fatalf("malformed path placeholder %q in %q", seg, pathKey)
		}
		name := seg[1 : len(seg)-1]
		if out[name] {
			t.Fatalf("duplicate path placeholder %q in %q", name, pathKey)
		}
		out[name] = true
	}
	return out
}

func validateSchema(t *testing.T, loc string, schema, compSchemas map[string]any) {
	t.Helper()
	if rawRef, hasRef := schema["$ref"]; hasRef {
		ref := nonEmptyString(rawRef)
		const prefix = "#/components/schemas/"
		name, ok := strings.CutPrefix(ref, prefix)
		if !ok || name == "" || compSchemas[name] == nil {
			t.Fatalf("%s has unresolved $ref %q", loc, ref)
		}
	}
	if schema["type"] == "array" {
		items, ok := schema["items"].(map[string]any)
		if !ok {
			t.Fatalf("%s array schema missing items object: %#v", loc, schema)
		}
		validateSchema(t, loc+".items", items, compSchemas)
	} else if rawItems, hasItems := schema["items"]; hasItems {
		items, ok := rawItems.(map[string]any)
		if !ok {
			t.Fatalf("%s items is not an object: %#v", loc, rawItems)
		}
		validateSchema(t, loc+".items", items, compSchemas)
	}

	if rawPattern, hasPattern := schema["pattern"]; hasPattern {
		pattern := nonEmptyString(rawPattern)
		if pattern == "" {
			t.Fatalf("%s has empty pattern", loc)
		}
		if _, err := regexp.Compile(pattern); err != nil {
			t.Fatalf("%s has invalid regex pattern %q: %v", loc, pattern, err)
		}
	}
	if rawFormat, hasFormat := schema["format"]; hasFormat {
		if nonEmptyString(rawFormat) == "" {
			t.Fatalf("%s has empty format", loc)
		}
	}
	if rawUnique, hasUnique := schema["uniqueItems"]; hasUnique {
		if _, ok := rawUnique.(bool); !ok {
			t.Fatalf("%s uniqueItems must be boolean, got %T", loc, rawUnique)
		}
	}
	if rawEnum, hasEnum := schema["enum"]; hasEnum {
		list, ok := rawEnum.([]any)
		if !ok || len(list) == 0 {
			t.Fatalf("%s enum must be a non-empty array", loc)
		}
	}
	if rawReq, hasReq := schema["required"]; hasReq {
		list, ok := rawReq.([]any)
		if !ok {
			t.Fatalf("%s required must be an array", loc)
		}
		seen := map[string]bool{}
		for _, item := range list {
			s := nonEmptyString(item)
			if s == "" || seen[s] {
				t.Fatalf("%s required has invalid/duplicate entry %#v", loc, item)
			}
			seen[s] = true
		}
	}
	for _, boundKey := range []string{"minLength", "maxLength", "minItems", "maxItems"} {
		if rawVal, ok := schema[boundKey]; ok {
			n, isNum := rawVal.(float64)
			if !isNum || n < 0 {
				t.Fatalf("%s %s invalid: %#v", loc, boundKey, rawVal)
			}
		}
	}
	for _, boundKey := range []string{"minimum", "maximum", "exclusiveMinimum", "exclusiveMaximum"} {
		if rawVal, ok := schema[boundKey]; ok {
			if _, isNum := rawVal.(float64); !isNum {
				t.Fatalf("%s %s invalid: %#v", loc, boundKey, rawVal)
			}
		}
	}

	if rawProps, ok := schema["properties"]; ok {
		props, ok := rawProps.(map[string]any)
		if !ok {
			t.Fatalf("%s properties is not an object", loc)
		}
		for k, v := range props {
			child, ok := v.(map[string]any)
			if !ok {
				t.Fatalf("%s.properties.%s is not an object", loc, k)
			}
			validateSchema(t, loc+".properties."+k, child, compSchemas)
		}
	}
	if rawAdd, ok := schema["additionalProperties"]; ok {
		if add, isObj := rawAdd.(map[string]any); isObj {
			validateSchema(t, loc+".additionalProperties", add, compSchemas)
		}
	}
	for _, comb := range []string{"oneOf", "anyOf", "allOf"} {
		if rawList, ok := schema[comb]; ok {
			list, ok := rawList.([]any)
			if !ok {
				t.Fatalf("%s %s is not an array", loc, comb)
			}
			for i, item := range list {
				child, ok := item.(map[string]any)
				if !ok {
					t.Fatalf("%s.%s[%d] is not an object", loc, comb, i)
				}
				validateSchema(t, loc+"."+comb+"["+strconv.Itoa(i)+"]", child, compSchemas)
			}
		}
	}
	if rawDefs, ok := schema["$defs"]; ok {
		defs, ok := rawDefs.(map[string]any)
		if !ok {
			t.Fatalf("%s $defs is not an object", loc)
		}
		for k, v := range defs {
			child, ok := v.(map[string]any)
			if !ok {
				t.Fatalf("%s.$defs.%s is not an object", loc, k)
			}
			validateSchema(t, loc+".$defs."+k, child, compSchemas)
		}
	}
}
