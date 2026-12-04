package gowuwu

import (
	"fmt"
	"math"
	"reflect"
	"strconv"
	"unicode/utf8"

	"github.com/gowuwu/gowuwu/internal/channel"
)

var builtinRules = map[string]struct{}{
	"required": {}, "omitempty": {}, "min": {}, "max": {},
}

func (p *inputPlan) validate(s *shared, ch string, v reflect.Value) error {
	var bad []FieldError
	for _, f := range p.fields {
		if ch != "" && !f.isExt && f.Name == "" {
			kind, _, _ := channel.Tag(f.Tag, ch)
			if !outsideKind(kind) {
				continue
			}
		}
		if msg := s.check(f, v.FieldByIndex(f.index)); msg != "" {
			bad = append(bad, FieldError{f.shown(ch), msg})
		}
	}
	return ValidationErrors(bad...)
}

// customRule is made by Rule.
type customRule struct {
	t     reflect.Type
	check func(v any, arg string) error
}

func (s *shared) check(f Field, v reflect.Value) string {
	for _, r := range f.rules {
		switch r.name {
		case "required":
			if v.IsZero() {
				return "is required"
			}
		case "omitempty":
			if v.IsZero() {
				return ""
			}
		case "min", "max":
			n, unit := size(v)
			limit, _ := strconv.ParseFloat(r.arg, 64)
			if r.name == "min" && n < limit {
				return "must be at least " + r.arg + unit
			}
			if r.name == "max" && n > limit {
				return "must be at most " + r.arg + unit
			}
		default:
			if err := s.rules[r.name].check(v.Interface(), r.arg); err != nil {
				return err.Error()
			}
		}
	}
	return ""
}

// sized is the kind of limit of min and max: "" if t can't have one.
func sized(t reflect.Type) string {
	switch k := t.Kind(); {
	case k == reflect.String:
		return "length"
	case k == reflect.Slice:
		return "items"
	case k >= reflect.Int && k <= reflect.Uintptr || k == reflect.Float32 || k == reflect.Float64:
		return "number"
	}
	return ""
}

func size(v reflect.Value) (n float64, unit string) {
	switch {
	case v.Kind() == reflect.String:
		return float64(utf8.RuneCountInString(v.String())), " characters"
	case v.Kind() == reflect.Slice:
		return float64(v.Len()), " items"
	case v.CanInt():
		return float64(v.Int()), ""
	case v.CanUint():
		return float64(v.Uint()), ""
	}
	return v.Float(), ""
}

// checkRules finds unknown rules, and rules for another type.
func (s *shared) checkRules(t reflect.Type, f Field) error {
	for _, r := range f.rules {
		switch r.name {
		case "required", "omitempty":
		case "min", "max":
			limit, err := strconv.ParseFloat(r.arg, 64)
			kind := sized(f.Type)
			if err != nil || math.IsNaN(limit) || math.IsInf(limit, 0) || kind == "" ||
				(kind != "number" && (limit < 0 || math.Trunc(limit) != limit || limit >= float64(math.MaxInt))) {
				return fmt.Errorf("%v.%s: %s needs a number, and a field with text, a list or a number", t, f.Name, r.name)
			}
		default:
			c, ok := s.rules[r.name]
			if !ok {
				return fmt.Errorf("%v.%s: unknown rule %q", t, f.Name, r.name)
			}
			if c.t != f.Type {
				return fmt.Errorf("%v.%s: the rule %q is for %v, not %v", t, f.Name, r.name, c.t, f.Type)
			}
		}
	}
	return nil
}
