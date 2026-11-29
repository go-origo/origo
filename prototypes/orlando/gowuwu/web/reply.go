package web

import (
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"github.com/gowuwu/gowuwu"
)

func tagged(t reflect.Type, at []int, f func(reflect.StructField, []int) error) error {
	if t == nil || t.Kind() != reflect.Struct {
		return nil
	}
	for i := range t.NumField() {
		sf, idx := t.Field(i), append(slices.Clone(at), i)
		_, status := sf.Tag.Lookup("status")
		_, header := sf.Tag.Lookup("header")
		var err error
		if status || header {
			err = f(sf, idx)
		} else if sf.Anonymous {
			err = tagged(sf.Type, idx, f)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// planReply reads the status and header tags of the output.
func (e *endpoint) planReply(cmd *gowuwu.Command) error {
	if cmd.Stream {
		e.statuses = []int{e.status}
		return nil
	}
	err := tagged(cmd.Output, nil, func(f reflect.StructField, _ []int) error {
		if h := f.Tag.Get("header"); h != "" {
			e.headers = append(e.headers, h)
			return nil
		}
		if f.Type.Kind() != reflect.Int {
			return fmt.Errorf("%v.%s must be an int", cmd.Output, f.Name)
		}
		for s := range strings.SplitSeq(f.Tag.Get("status"), ",") {
			n, err := strconv.Atoi(strings.TrimSpace(s))
			if err != nil || n < 200 || n > 399 {
				return fmt.Errorf("%v.%s: %q isn't a success status", cmd.Output, f.Name, s)
			}
			e.statuses = append(e.statuses, n)
		}
		return nil
	})
	if e.statuses == nil {
		e.statuses = []int{e.status}
	}
	e.status = e.statuses[0]
	return err
}

func (e *endpoint) details(w http.ResponseWriter, out any) (int, error) {
	status := e.status
	v := reflect.ValueOf(out)
	set := http.Header{}
	err := tagged(v.Type(), nil, func(f reflect.StructField, at []int) error {
		x := v.FieldByIndex(at)
		name := f.Tag.Get("header")
		switch c := x.Interface().(type) {
		case http.Cookie:
			if c.Name != "" {
				set.Add("Set-Cookie", c.String())
			}
			return nil
		}
		if name != "" {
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

// errorHeaders writes the fields of an error with a header tag.
func errorHeaders(w http.ResponseWriter, data any) {
	v := reflect.ValueOf(data)
	_ = tagged(v.Type(), nil, func(f reflect.StructField, at []int) error {
		if h := f.Tag.Get("header"); h != "" {
			w.Header().Set(h, fmt.Sprint(v.FieldByIndex(at).Interface()))
		}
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
				_ = tagged(reflect.TypeOf(e.Data), nil, func(f reflect.StructField, _ []int) error {
					if h := f.Tag.Get("header"); h != "" {
						headers[h] = object{"schema": s.Type(f.Type)}
					}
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
