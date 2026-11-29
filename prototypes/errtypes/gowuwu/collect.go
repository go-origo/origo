package gowuwu

import "reflect"

func collectErrors(types ...reflect.Type) []error {
	seen := map[reflect.Type]bool{}
	var out []error
	var walk func(reflect.Type)
	walk = func(t reflect.Type) {
		for t.Kind() == reflect.Pointer || t.Kind() == reflect.Slice || t.Kind() == reflect.Array || t.Kind() == reflect.Map {
			t = t.Elem()
		}
		if seen[t] {
			return
		}
		seen[t] = true
		out = append(out, registry[t]...)
		if reflect.PointerTo(t).Implements(errorerType) {
			out = append(out, reflect.New(t).Interface().(Errorer).Errors()...)
		}
		if t.Kind() != reflect.Struct || isText(t) {
			return
		}
		for i := range t.NumField() {
			if f := t.Field(i); f.IsExported() {
				walk(f.Type)
			}
		}
	}
	for _, t := range types {
		walk(t)
	}
	return dedupe(out)
}

func dedupe(errs []error) []error {
	seen := map[any]bool{}
	var out []error
	for _, e := range errs {
		var key any = e
		if t := reflect.TypeOf(e); t.Kind() == reflect.Struct || !t.Comparable() {
			key = t
		}
		if !seen[key] {
			seen[key] = true
			out = append(out, e)
		}
	}
	return out
}
