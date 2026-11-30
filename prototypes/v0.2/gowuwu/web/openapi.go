package web

import (
	"encoding/json/v2"
	"net/http"
	"path"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"

	"github.com/gowuwu/gowuwu"
)

type object = map[string]any

// spec is the OpenAPI document. Schemas, descriptions and errors come from the core; the
// routes, statuses and media types are HTTP's.
func (s *server) spec() ([]byte, error) {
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
	for _, cmd := range s.app.Commands() {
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
		"paths": paths, "components": object{"schemas": schemas.Named(), "securitySchemes": object{
			"authorization": object{"type": "apiKey", "in": "header", "name": "Authorization"},
		}},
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
	for _, o := range cmd.Outside {
		if o.Channel != gowuwu.HTTP {
			continue
		}
		if strings.EqualFold(o.Name, "Authorization") && o.Kind == "header" {
			op["security"] = []object{{"authorization": []string{}}} // OpenAPI ignores it as a parameter
		} else if !slices.ContainsFunc(params, func(p object) bool {
			return p["in"] == o.Kind && strings.EqualFold(p["name"].(string), o.Name)
		}) {
			params = append(params, object{"name": o.Name, "in": o.Kind, "required": o.Required, "schema": object{"type": "string"}})
		}
	}
	if params != nil {
		op["parameters"] = params
	}
	errs := slices.Clone(cmd.Errors)
	if len(cmd.Fields) > 0 || slices.ContainsFunc(cmd.Outside, func(o gowuwu.Outside) bool { return o.Channel == gowuwu.HTTP }) {
		errs = append(errs, errBadInput)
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
	if e.headers != nil {
		hs := object{}
		for _, h := range e.headers {
			hs[h] = object{"schema": object{"type": "string"}}
		}
		ok["headers"] = hs
	}
	replies := object{}
	for _, status := range e.statuses {
		r := object{}
		for k, v := range ok {
			r[k] = v
		}
		r["description"] = http.StatusText(status)
		replies[strconv.Itoa(status)] = r
	}
	errorReplies(append(errs, errInternal), s, replies)
	op["responses"] = replies
	return op
}
