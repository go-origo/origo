package web

import (
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"github.com/gowuwu/gowuwu"
	"github.com/gowuwu/gowuwu/internal/channel"
)

// tagged visits the fields with an http tag. The core has already checked them.
func tagged(t reflect.Type, at []int, f func(sf reflect.StructField, at []int, kind, value string) error) error {
	if t == nil || t.Kind() != reflect.Struct {
		return nil
	}
	for i := range t.NumField() {
		sf, idx := t.Field(i), append(slices.Clone(at), i)
		var err error
		if kind, value, ok := channel.Tag(sf.Tag, "http"); ok {
			err = f(sf, idx, kind, value)
		} else if _, result := sf.Tag.Lookup("result"); sf.Anonymous && !result {
			err = tagged(sf.Type, idx, f)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// planReply reads the statuses and headers of the output.
func (e *endpoint) planReply(cmd *gowuwu.Command) {
	if !cmd.Stream {
		_ = tagged(cmd.Output, nil, func(_ reflect.StructField, _ []int, kind, value string) error {
			if kind == "header" {
				e.headers = append(e.headers, value)
				return nil
			}
			for s := range strings.SplitSeq(value, ",") {
				n, _ := strconv.Atoi(s)
				e.statuses = append(e.statuses, n)
			}
			return nil
		})
	}
	if e.statuses == nil {
		e.statuses = []int{200}
		if cmd.Out == nil {
			e.statuses = []int{204}
		}
	}
	e.status = e.statuses[0]
}

func (e *endpoint) details(w http.ResponseWriter, out any) (int, error) {
	status := e.status
	v := reflect.ValueOf(out)
	set := http.Header{}
	err := tagged(v.Type(), nil, func(f reflect.StructField, at []int, kind, name string) error {
		x := v.FieldByIndex(at)
		if c, ok := x.Interface().(http.Cookie); ok {
			if c.Name != "" {
				set.Add("Set-Cookie", c.String())
			}
			return nil
		}
		if kind == "header" {
			if s := fmt.Sprint(x.Interface()); s != "" {
				set.Set(name, s)
			} else if d := f.Tag.Get("default"); d != "" {
				set.Set(name, d)
			}
			return nil
		}
		if n := int(x.Int()); n != 0 {
			status = n
		}
		if !slices.Contains(e.statuses, status) {
			return fmt.Errorf("the status %d isn't in the tag of %v", status, v.Type())
		}
		return nil
	})
	if err == nil {
		for k, vs := range set {
			w.Header()[k] = vs
		}
	}
	return status, err
}

// errorHeaders writes the headers of an error.
func errorHeaders(w http.ResponseWriter, data any) {
	v := reflect.ValueOf(data)
	_ = tagged(v.Type(), nil, func(_ reflect.StructField, at []int, _, name string) error {
		w.Header().Set(name, fmt.Sprint(v.FieldByIndex(at).Interface()))
		return nil
	})
}

// errorReplies groups errors by status. Each one has its exact code.
func errorReplies(errs []*gowuwu.Error, s *gowuwu.Schemas, replies object) {
	byStatus := map[int][]*gowuwu.Error{}
	for _, e := range errs {
		if !slices.ContainsFunc(byStatus[e.Status], func(o *gowuwu.Error) bool { return o.Code == e.Code }) {
			byStatus[e.Status] = append(byStatus[e.Status], e)
		}
	}
	for status, errs := range byStatus {
		var text, plain []string
		var schemas []object
		headers := object{}
		for _, e := range errs {
			text = append(text, e.Message)
			if e.Data != nil {
				_ = tagged(reflect.TypeOf(e.Data), nil, func(f reflect.StructField, _ []int, _, name string) error {
					headers[name] = object{"schema": s.Type(f.Type)}
					return nil
				})
			}
			body := e.Body()
			if body == nil {
				plain = append(plain, e.Code)
				continue
			}
			o := problemSchema(s, []string{e.Code})
			t := reflect.TypeOf(body)
			for k, v := range s.Members(t)["properties"].(map[string]any) {
				o["properties"].(map[string]any)[k] = v
				o["required"] = append(o["required"].([]string), k)
			}
			schemas = append(schemas, o)
		}
		if plain != nil {
			schemas = append(schemas, problemSchema(s, plain))
		}
		schema := schemas[0]
		if len(schemas) > 1 {
			schema = object{"oneOf": schemas}
		}
		replies[strconv.Itoa(status)] = object{"description": strings.Join(text, "; "),
			"content": object{"application/problem+json": object{"schema": schema}}}
		if len(headers) > 0 {
			replies[strconv.Itoa(status)].(object)["headers"] = headers
		}
	}
}

func problemSchema(s *gowuwu.Schemas, codes []string) object {
	o := s.Members(reflect.TypeFor[Problem]())
	o["properties"].(map[string]any)["code"] = object{"type": "string", "enum": codes}
	return o
}
