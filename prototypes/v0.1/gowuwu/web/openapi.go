package web

import (
	"encoding/json/v2"
	"net/http"
	"path"
	"reflect"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"

	"github.com/gowuwu/gowuwu"
)

type object = map[string]any

// spec is the OpenAPI document. Schemas, descriptions and errors come from the core; the
// routes, statuses and media types are HTTP's.
func (s *server) spec(cmds []*gowuwu.Command) ([]byte, error) {
	about := struct{ title, version string }{s.cfg.Title, s.cfg.Version}
	if build, ok := debug.ReadBuildInfo(); ok {
		if about.title == "" {
			about.title = path.Base(build.Main.Path)
		}
		if about.version == "" {
			about.version = build.Main.Version
		}
	}
	schemas := gowuwu.NewSchemas("#/components/schemas/")
	paths := object{}
	for _, cmd := range cmds {
		e := s.endpoints[cmd]
		if e == nil || e.raw {
			continue
		}
		p, _ := paths[e.path].(object)
		if p == nil {
			p = object{}
			paths[e.path] = p
		}
		p[strings.ToLower(e.method)] = e.operation(cmd, schemas)
	}
	return json.Marshal(object{
		"openapi": "3.1.0", "info": object{"title": about.title, "version": about.version},
		"paths": paths, "components": object{"schemas": schemas.Named()},
	}, json.Deterministic(true))
}

func (e *endpoint) operation(cmd *gowuwu.Command, s *gowuwu.Schemas) object {
	summary := strings.ReplaceAll(cmd.Name, ".", " ")
	op := object{"operationId": cmd.Name, "summary": strings.ToUpper(summary[:1]) + summary[1:]}
	if tag, _, ok := strings.Cut(cmd.Name, "."); ok {
		op["tags"] = []string{tag}
	}
	if cmd.Doc != "" {
		op["description"] = cmd.Doc
	}
	var params []object
	for _, p := range e.params {
		params = append(params, object{"name": p.name, "in": p.from,
			"required": p.Required || p.from == "path", "schema": s.Field(p.Field)})
	}
	if params != nil {
		op["parameters"] = params
	}
	errs := slices.Clone(cmd.Errors)
	if len(cmd.Fields) > 0 {
		errs = append(errs, gowuwu.Invalid("the input is not valid"))
	}
	if e.body != nil {
		body := s.Object(e.body)
		op["requestBody"] = object{"required": slices.ContainsFunc(e.body, func(f gowuwu.Field) bool { return f.Required }),
			"content": object{"application/json": object{"schema": body}, "application/x-www-form-urlencoded": object{"schema": body}}}
		errs = append(errs, errTooLarge, errBodyKind)
	}
	ok := object{"description": http.StatusText(e.status)}
	if cmd.Out != nil {
		content := object{"schema": s.Type(cmd.Out)}
		ok["content"] = object{"application/json": content}
		if cmd.Stream {
			ok["description"] = "One value per line or per event"
			ok["content"] = object{"application/x-ndjson": content, "text/event-stream": content}
		}
	}
	replies := object{strconv.Itoa(e.status): ok}
	for _, err := range append(errs, errInternal) {
		code := strconv.Itoa(statusOf(err))
		if old, dup := replies[code].(object); dup {
			if d := old["description"].(string); !strings.Contains(d, err.Detail) {
				old["description"] = d + "; " + err.Detail
			}
			continue
		}
		replies[code] = object{"description": err.Detail,
			"content": object{"application/problem+json": object{"schema": s.Type(reflect.TypeFor[Problem]())}}}
	}
	op["responses"] = replies
	return op
}
