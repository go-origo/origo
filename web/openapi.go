package web

import (
	"cmp"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strings"

	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/channel"
	"github.com/go-origo/origo/openapi"
)

func validateOpenAPIPaths(endpoints []*endpoint) error {
	if len(endpoints) <= 1 {
		return nil
	}
	var errs []error
	at := make(map[[2]string]string, len(endpoints))
	for _, e := range endpoints {
		if e.undocumented {
			continue
		}
		path, method := specPath(e.path), strings.ToLower(e.method)
		if prev, dup := at[[2]string{path, method}]; dup { // such as {key} and {key...}
			errs = append(errs, fmt.Errorf("%s: %s %s is also documented at %s", e.cmd.At, e.method, path, prev))
			continue
		}
		at[[2]string{path, method}] = e.cmd.At
	}
	return errors.Join(errs...)
}

func (s *Server) document(b *core.Built, endpoints []*endpoint) ([]byte, error) {
	endpoints = slices.DeleteFunc(slices.Clone(endpoints), func(e *endpoint) bool { return e.undocumented })
	if err := validateOpenAPIPaths(endpoints); err != nil {
		return nil, err
	}
	schemas := b.Schemas("#/components/schemas/")
	doc := &openapi.Document{
		OpenAPI: "3.1.0",
		// title and version are required by OpenAPI 3.1.0 §4.8.2.
		Info:  openapi.Info{Title: cmp.Or(s.cfg.Title, "API"), Version: cmp.Or(s.cfg.Version, "0.0.0"), Description: s.cfg.Description},
		Paths: map[string]map[string]*openapi.Operation{},
	}
	for _, e := range endpoints {
		path, method := specPath(e.path), strings.ToLower(e.method)
		if doc.Paths[path] == nil {
			doc.Paths[path] = map[string]*openapi.Operation{}
		}
		doc.Paths[path][method] = e.operation(schemas)
	}
	nameOperations(doc, endpoints)
	doc.Components.Schemas = schemas.Named()
	b.EditOpenAPI(doc)    // hooks run inside Build: one that calls Spec, Handler or Build deadlocks
	if doc.Paths == nil { // a hook may have cleared it
		doc.Paths = map[string]map[string]*openapi.Operation{}
	}
	return channel.MarshalJSON(doc, json.Deterministic(true))
}

// nameOperations gives the operations without Tags or an OperationID in their Doc those of
// their function: orders.List is the operation "orders.List" of the tag "orders". An
// operationId must be unique, so routes that would share one get none.
func nameOperations(doc *openapi.Document, endpoints []*endpoint) {
	names := make([]string, len(endpoints))
	uses := map[string]int{}
	for i, e := range endpoints {
		if pkg, name := channel.SplitFunc(e.cmd.Func); name != "" {
			names[i] = pkg + "." + name
		}
		uses[cmp.Or(e.cmd.Doc.OperationID, names[i])]++
	}
	for i, e := range endpoints {
		if names[i] == "" {
			continue
		}
		op := doc.Paths[specPath(e.path)][strings.ToLower(e.method)]
		if len(op.Tags) == 0 {
			pkg, _ := channel.SplitFunc(e.cmd.Func)
			op.Tags = []string{pkg}
		}
		if op.OperationID == "" && uses[names[i]] == 1 {
			op.OperationID = names[i]
		}
	}
}

// specPath writes {rest...} as {rest}, which is what OpenAPI knows.
func specPath(path string) string {
	if !strings.Contains(path, "...") {
		return path
	}
	segs := strings.Split(path, "/")
	for i, seg := range segs {
		if name, wildcard, ok := channel.PathParam(seg); ok && wildcard {
			segs[i] = "{" + name + "}"
		}
	}
	return strings.Join(segs, "/")
}

func (e *endpoint) operation(s *core.Schemas) *openapi.Operation {
	op := &openapi.Operation{
		Summary:     e.cmd.Doc.Summary,
		Description: e.cmd.Doc.Description,
		OperationID: e.cmd.Doc.OperationID,
		Tags:        slices.Clone(e.cmd.Doc.Tags),
		Responses:   map[string]*openapi.Response{},
	}
	for _, p := range e.params {
		op.Parameters = append(op.Parameters, openapi.Parameter{Name: p.name, In: p.from, Required: p.Required || p.from == "path", Schema: s.Field(p.Field)})
	}
	for _, o := range e.view.Outside {
		// OpenAPI 3.1.0 §4.8.12.1: these header parameters are ignored, so leave them out.
		if o.Channel == "http" && !(o.Kind == "header" && slices.ContainsFunc([]string{"Authorization", "Accept", "Content-Type"}, func(h string) bool { return strings.EqualFold(h, o.Name) })) {
			op.Parameters = append(op.Parameters, openapi.Parameter{Name: o.Name, In: o.Kind, Required: o.Field.Required, Schema: s.Field(o.Field)})
		}
	}
	errs := slices.Clone(e.view.Errors)
	if len(e.view.Fields)+len(e.view.Outside) > 0 {
		errs = append(errs, &core.Error{Category: core.CategoryInvalid, Code: "invalid_input", Message: "the input is not valid"})
	}
	if e.hasBody {
		required := slices.ContainsFunc(e.body, func(f core.Field) bool { return f.Required })
		op.RequestBody = &openapi.Body{Required: required, Content: map[string]openapi.Media{"application/json": {Schema: s.Object(e.body)}}}
		for _, x := range []struct {
			status        int
			code, message string
		}{{413, "body_too_large", "the body is too large"}, {415, "unsupported_body", "send JSON"}, {400, "invalid_body", "the body can't be read"}} {
			errs = append(errs, &core.Error{
				Category: core.CategoryInvalid, Code: x.code, Message: x.message,
				Tag: reflect.StructTag(fmt.Sprintf(`http:"status=%d"`, x.status)),
			})
		}
	}
	oks := e.out.Statuses
	if oks == nil {
		oks = []int{e.status}
	}
	for _, status := range oks {
		op.Responses[fmt.Sprint(status)] = e.success(s, status)
	}
	e.errors(op, s, append(errs, core.Internal))
	return op
}

func statusDescription(status int) string {
	if text := http.StatusText(status); text != "" {
		return text
	}
	return fmt.Sprintf("HTTP %d", status)
}

func (e *endpoint) success(s *core.Schemas, status int) *openapi.Response {
	r := &openapi.Response{Description: statusDescription(status)}
	out := e.out
	if e.cmd.Stream {
		r.Description = "Server-Sent Events: an `item` event per item, then `done`, or `error` with a problem+json body"
		r.Content = map[string]openapi.Media{"text/event-stream": {Schema: s.Type(out.Result)}}
		return r
	}
	if out.Result != nil && !out.HeaderOnly {
		r.Content = map[string]openapi.Media{"application/json": {Schema: s.Type(out.Result)}}
	}
	for _, f := range out.Headers {
		if r.Headers == nil {
			r.Headers = map[string]openapi.Header{}
		}
		r.Headers[f.Name] = openapi.Header{Schema: headerSchema(s, f.Type)}
		if out.Result == nil || out.HeaderOnly || !isContentType(f) {
			continue
		}
		contentType, fallback := f.Tag.Get("default"), ""
		switch out.Result {
		case reflect.TypeFor[[]byte]():
			fallback = "application/octet-stream"
		case reflect.TypeFor[string]():
			fallback = "text/plain"
		default:
			continue
		}
		schema := &openapi.Schema{Type: "string", ContentMediaType: contentType}
		if contentType == "" {
			contentType, schema = fallback, &openapi.Schema{}
		}
		r.Content = map[string]openapi.Media{contentType: {Schema: schema}}
	}
	if noBody(status) {
		r.Content = nil
	}
	return r
}

func headerSchema(s *core.Schemas, t reflect.Type) *openapi.Schema {
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	switch {
	case t.Kind() == reflect.Slice:
		return &openapi.Schema{Type: "array", Items: headerSchema(s, t.Elem())}
	case t.Kind() == reflect.Struct:
		return &openapi.Schema{Type: "string"} // a cookie, or a type with its own text
	}
	if pt := reflect.PointerTo(t); (pt.Implements(stringerT) || pt.Implements(textT)) && t.String() != "time.Duration" {
		return &openapi.Schema{Type: "string"}
	}
	return s.Type(t)
}

func (e *endpoint) errors(op *openapi.Operation, s *core.Schemas, errs []*core.Error) {
	byStatus := map[int][]*core.Error{}
	for _, x := range errs {
		status := statusOf(x)
		byStatus[status] = append(byStatus[status], x)
	}
	for status, errs := range byStatus {
		r := &openapi.Response{Description: statusDescription(status)}
		var plain []string
		var all []*openapi.Schema
		for _, x := range errs {
			for _, f := range x.Headers() {
				if r.Headers == nil {
					r.Headers = map[string]openapi.Header{}
				}
				r.Headers[f.Name] = openapi.Header{Schema: headerSchema(s, f.Type)}
			}
			if len(x.Body()) == 0 {
				plain = append(plain, x.Code)
				continue
			}
			o := problemSchema([]string{x.Code})
			for _, f := range x.Body() {
				o.Properties[f.Name] = s.Type(f.Type)
				o.Required = append(o.Required, f.Name)
			}
			slices.Sort(o.Required)
			all = append(all, o)
		}
		if plain != nil {
			slices.Sort(plain)
			all = append(all, problemSchema(plain))
		}
		schema := all[0]
		if len(all) > 1 {
			schema = &openapi.Schema{OneOf: all}
		}
		r.Content = map[string]openapi.Media{"application/problem+json": {Schema: schema}}
		op.Responses[fmt.Sprint(status)] = r
	}
}

func problemSchema(codes []string) *openapi.Schema {
	text := func() *openapi.Schema { return &openapi.Schema{Type: "string"} }
	o := &openapi.Schema{Type: "object", Required: []string{"title", "status", "code", "detail"}, Properties: map[string]*openapi.Schema{
		"title": text(), "status": {Type: "integer"}, "code": {Type: "string", Enum: codes}, "detail": text(),
	}}
	if slices.Contains(codes, "invalid_input") {
		o.Properties["errors"] = &openapi.Schema{Type: "array", Items: &openapi.Schema{Type: "object",
			Properties: map[string]*openapi.Schema{"field": text(), "message": text()}, Required: []string{"field", "message"}}}
	}
	return o
}
