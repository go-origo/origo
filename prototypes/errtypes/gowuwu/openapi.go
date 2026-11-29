package gowuwu

import (
	"encoding/json"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"time"
)

type obj = map[string]any

func (a *App) Spec() ([]byte, error) {
	a.build()
	paths := obj{}
	for _, r := range a.routes {
		op := obj{"operationId": r.name, "responses": responses(r)}
		params := pathParams(r.path)
		var parameters []any
		for _, f := range fields(r.in) {
			switch {
			case contains(params, f.name):
				parameters = append(parameters, obj{"name": f.name, "in": "path", "required": true, "schema": schemaOf(f.typ)})
			case r.method == http.MethodGet || r.method == http.MethodDelete:
				parameters = append(parameters, obj{"name": f.name, "in": "query", "schema": schemaOf(f.typ)})
			}
		}
		if len(parameters) > 0 {
			op["parameters"] = parameters
		}
		if r.method == http.MethodPost || r.method == http.MethodPut {
			op["requestBody"] = obj{"required": true, "content": content("application/json", objectSchema(r.in, params))}
		}
		item, _ := paths[r.path].(obj)
		if item == nil {
			item = obj{}
			paths[r.path] = item
		}
		item[strings.ToLower(r.method)] = op
	}
	return json.MarshalIndent(obj{
		"openapi": "3.1.0",
		"info":    obj{"title": a.title, "version": a.version},
		"paths":   paths,
	}, "", "  ")
}

func responses(r *Route) obj {
	res := obj{}
	if r.out == noOutputType {
		res["204"] = obj{"description": "No Content"}
	} else {
		res[strconv.Itoa(r.status)] = obj{"description": "OK", "content": content("application/json", schemaOf(r.out))}
	}
	var order []int
	byStatus := map[int][]error{}
	for _, e := range r.errs {
		s := statusOf(e)
		if byStatus[s] == nil {
			order = append(order, s)
		}
		byStatus[s] = append(byStatus[s], e)
	}
	for _, s := range order {
		var titles []string
		var schemas []any
		seen := map[string]bool{}
		for _, e := range byStatus[s] {
			titles = append(titles, e.Error())
			sc := problemSchema(e, s)
			key, _ := json.Marshal(sc)
			if !seen[string(key)] {
				seen[string(key)] = true
				schemas = append(schemas, sc)
			}
		}
		var schema any = schemas[0]
		if len(schemas) > 1 {
			schema = obj{"oneOf": schemas}
		}
		res[strconv.Itoa(s)] = obj{"description": strings.Join(titles, "; "), "content": content("application/problem+json", schema)}
	}
	return res
}

func problemSchema(e error, status int) obj {
	props := obj{
		"type":   obj{"type": "string"},
		"title":  obj{"type": "string"},
		"status": obj{"type": "integer", "const": status},
	}
	required := []string{"type", "title", "status"}
	if t := reflect.TypeOf(e); t.Kind() == reflect.Struct {
		for _, f := range fields(t) {
			props[f.name] = schemaOf(f.typ)
			required = append(required, f.name)
		}
	}
	return obj{"type": "object", "properties": props, "required": required}
}

func content(mediaType string, schema any) obj {
	return obj{mediaType: obj{"schema": schema}}
}

func objectSchema(t reflect.Type, exclude []string) obj {
	props := obj{}
	var required []string
	for _, f := range fields(t) {
		if contains(exclude, f.name) {
			continue
		}
		s := schemaOf(f.typ)
		if f.max > 0 {
			s["maxLength"] = f.max
		}
		if f.required {
			s["minLength"] = 1
			required = append(required, f.name)
		}
		props[f.name] = s
	}
	s := obj{"type": "object", "properties": props, "additionalProperties": false}
	if len(required) > 0 {
		s["required"] = required
	}
	return s
}

func schemaOf(t reflect.Type) obj {
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if t == reflect.TypeFor[time.Time]() {
		return obj{"type": "string", "format": "date-time"}
	}
	if isText(t) {
		return obj{"type": "string"}
	}
	switch t.Kind() {
	case reflect.String:
		return obj{"type": "string"}
	case reflect.Bool:
		return obj{"type": "boolean"}
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return obj{"type": "integer"}
	case reflect.Float32, reflect.Float64:
		return obj{"type": "number"}
	case reflect.Slice, reflect.Array:
		return obj{"type": "array", "items": schemaOf(t.Elem())}
	case reflect.Map:
		return obj{"type": "object", "additionalProperties": schemaOf(t.Elem())}
	case reflect.Struct:
		s := objectSchema(t, nil)
		delete(s, "additionalProperties")
		for _, p := range s["properties"].(obj) {
			delete(p.(obj), "minLength")
			delete(p.(obj), "maxLength")
		}
		delete(s, "required")
		return s
	}
	return obj{}
}
