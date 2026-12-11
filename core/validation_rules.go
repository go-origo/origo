package core

import (
	"fmt"
	"math"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

var builtinRules = map[string]struct{}{
	"required": {}, "omitempty": {}, "min": {}, "max": {}, "len": {},
	"gt": {}, "gte": {}, "lt": {}, "lte": {}, "oneof": {},
	"email": {}, "url": {}, "uuid": {}, "alpha": {}, "alphanum": {},
	"numeric": {}, "ascii": {}, "startswith": {}, "endswith": {}, "contains": {},
	"ip": {}, "ipv4": {}, "ipv6": {}, "cidr": {}, "hostname": {},
	"fqdn": {}, "datetime": {}, "e164": {}, "semver": {}, "hexcolor": {},
	"lowercase": {}, "uppercase": {}, "excludes": {}, "regexp": {}, "unique": {},
	"eqfield": {}, "nefield": {}, "gtfield": {}, "gtefield": {}, "ltfield": {},
	"ltefield": {}, "ulid": {}, "base64": {}, "json": {}, "mac": {},
	"timezone": {}, "multipleof": {}, "digits": {}, "before": {}, "after": {},
}

func readRules(tag reflect.StructTag) []rule {
	var rules []rule
	if value := tag.Get("validate"); value != "" {
		for part := range strings.SplitSeq(value, ",") {
			name, arg, _ := strings.Cut(part, "=")
			rules = append(rules, rule{name, arg})
		}
	}
	return rules
}

type customRule struct {
	at    string
	check func(v any, arg string) error
}

type ruleOp uint8

const (
	opUnknown ruleOp = iota
	opRequired
	opOmitempty
	opCustom
	opCrossField
	opMin
	opMax
	opLen
	opGt
	opGte
	opLt
	opLte
	opUnique
	opOneOf
	opEmail
	opURL
	opUUID
	opAlpha
	opAlphanum
	opNumeric
	opASCII
	opStartsWith
	opEndsWith
	opContains
	opExcludes
	opIP
	opIPv4
	opIPv6
	opCIDR
	opHostname
	opFQDN
	opDatetime
	opE164
	opSemver
	opHexcolor
	opLowercase
	opUppercase
	opRegexp
	opULID
	opBase64
	opJSON
	opMAC
	opTimezone
	opDigits
	opMultipleOf
	opBefore
	opAfter
)

type boundKind uint8

const (
	boundDuration boundKind = iota
	boundString
	boundLen
	boundInt
	boundUint
	boundFloat
)

type compiledRule struct {
	rule
	op             ruleOp
	bKind          boundKind
	deref          int
	number         float64
	iBound         int64
	uBound         uint64
	hasIBound      bool
	hasUBound      bool
	length         int
	duration       time.Duration
	options        []string
	re             *regexp.Regexp
	layout         string
	when           time.Time
	relative       bool
	float32        bool
	otherIndex     []int
	otherSingleIdx int
	otherDeref     int
	otherName      string
	custom         func(any, string) error
	message        string
}

func indirectType(t reflect.Type) reflect.Type {
	var seen []reflect.Type
	for t.Kind() == reflect.Pointer && !slices.Contains(seen, t) {
		seen = append(seen, t)
		t = t.Elem()
	}
	return t
}

func compileRule(r rule, t reflect.Type, rules map[string]map[reflect.Type]customRule) (compiledRule, error) {
	return compileRuleWithParent(nil, Field{Type: t}, r, rules)
}

func compileRuleWithParent(parentType reflect.Type, self Field, r rule, rules map[string]map[reflect.Type]customRule) (compiledRule, error) {
	t := self.Type
	out := compiledRule{rule: r, otherSingleIdx: -1}
	base := indirectType(t)
	for at := t; at != base; at = at.Elem() {
		out.deref++
	}
	switch r.name {
	case "required", "omitempty":
		if r.arg != "" {
			return out, fmt.Errorf("%s takes no argument", r.name)
		}
		if r.name == "required" {
			out.op = opRequired
		} else {
			out.op = opOmitempty
		}
	case "min", "max", "len", "gt", "gte", "lt", "lte":
		switch r.name {
		case "min":
			out.op = opMin
		case "max":
			out.op = opMax
		case "len":
			out.op = opLen
		case "gt":
			out.op = opGt
		case "gte":
			out.op = opGte
		case "lt":
			out.op = opLt
		case "lte":
			out.op = opLte
		}
		var err error
		unit := ""
		switch kind := sized(base); {
		case kind == "length" || kind == "items":
			out.length, err = strconv.Atoi(r.arg)
			if err != nil && (r.name == "min" || r.name == "max") {
				// Accept whole-valued float literals (e.g. "3.0") for min/max compatibility.
				if n, parseErr := strconv.ParseFloat(r.arg, 64); parseErr == nil &&
					n >= 0 && n < float64(math.MaxInt) && math.Trunc(n) == n {
					out.length, err = int(n), nil
				}
			}
			if err != nil || out.length < 0 {
				return out, fmt.Errorf("%s needs a nonnegative integer length", r.name)
			}
			if kind == "length" {
				out.bKind = boundString
				unit = " characters"
			} else {
				out.bKind = boundLen
				unit = " items"
			}
		case r.name == "len" || kind == "":
			return out, fmt.Errorf("%s cannot be used with %v", r.name, t)
		case base == durationT:
			out.bKind = boundDuration
			out.duration, err = time.ParseDuration(r.arg)
			if err != nil {
				return out, fmt.Errorf("%s needs a Go duration: %w", r.name, err)
			}
		default:
			out.number, err = strconv.ParseFloat(r.arg, 64)
			if err != nil || math.IsNaN(out.number) || math.IsInf(out.number, 0) {
				return out, fmt.Errorf("%s needs a finite number", r.name)
			}
			switch k := base.Kind(); {
			case k >= reflect.Int && k <= reflect.Int64:
				out.bKind = boundInt
				out.iBound, err = strconv.ParseInt(r.arg, 10, 64)
				out.hasIBound = err == nil
			case k >= reflect.Uint && k <= reflect.Uintptr:
				out.bKind = boundUint
				out.uBound, err = strconv.ParseUint(strings.TrimPrefix(r.arg, "+"), 10, 64)
				out.hasUBound = err == nil
			default:
				out.bKind = boundFloat
			}
		}
		prefix := map[string]string{
			"min": "must be at least ", "gte": "must be at least ",
			"max": "must be at most ", "lte": "must be at most ",
			"len": "must be exactly ", "gt": "must be greater than ", "lt": "must be less than ",
		}
		out.message = prefix[r.name] + r.arg + unit
	case "multipleof":
		var err error
		switch k := base.Kind(); {
		case base == durationT:
			out.bKind = boundDuration
			out.duration, err = time.ParseDuration(r.arg)
			if err != nil || out.duration <= 0 {
				return out, fmt.Errorf("multipleof needs a positive Go duration")
			}
		case k >= reflect.Int && k <= reflect.Int64:
			out.bKind = boundInt
			out.iBound, err = strconv.ParseInt(r.arg, 10, 64)
			if err != nil || out.iBound <= 0 {
				return out, fmt.Errorf("multipleof needs a positive integer for %v", t)
			}
		case k >= reflect.Uint && k <= reflect.Uintptr:
			out.bKind = boundUint
			out.uBound, err = strconv.ParseUint(r.arg, 10, 64)
			if err != nil || out.uBound == 0 {
				return out, fmt.Errorf("multipleof needs a positive integer for %v", t)
			}
		case k == reflect.Float32 || k == reflect.Float64:
			out.bKind = boundFloat
			out.float32 = k == reflect.Float32
			out.number, err = strconv.ParseFloat(r.arg, 64)
			if err != nil || !(out.number > 0) || math.IsInf(out.number, 0) {
				return out, fmt.Errorf("multipleof needs a positive finite number")
			}
		default:
			return out, fmt.Errorf("multipleof cannot be used with %v", t)
		}
		if out.bKind != boundFloat {
			out.number, _ = strconv.ParseFloat(r.arg, 64)
		}
		out.op = opMultipleOf
		out.message = "must be a multiple of " + r.arg
	case "before", "after":
		if base != timeT {
			return out, fmt.Errorf("%s needs a time.Time field", r.name)
		}
		if rest, ok := strings.CutPrefix(r.arg, "now"); ok {
			out.relative = true
			if rest != "" {
				offset, err := time.ParseDuration(rest)
				if err != nil || rest[0] != '+' && rest[0] != '-' {
					return out, fmt.Errorf("%s needs now, now+<duration>, now-<duration>, an RFC 3339 time, or a 2006-01-02 date", r.name)
				}
				out.duration = offset
			}
		} else if when, err := time.Parse(time.RFC3339, r.arg); err == nil {
			out.when = when
		} else if when, err := time.Parse(time.DateOnly, r.arg); err == nil {
			out.when = when
		} else {
			return out, fmt.Errorf("%s needs now, now+<duration>, now-<duration>, an RFC 3339 time, or a 2006-01-02 date", r.name)
		}
		if r.name == "before" {
			out.op = opBefore
		} else {
			out.op = opAfter
		}
		out.message = "must be " + r.name + " " + r.arg
		if out.relative {
			out.message = relativeTimeMessage(r.name, r.arg[len("now"):], out.duration)
		}
	case "unique":
		if r.arg != "" {
			return out, fmt.Errorf("%s takes no argument", r.name)
		}
		if base.Kind() != reflect.Slice && base.Kind() != reflect.Array {
			return out, fmt.Errorf("%s needs a slice or array field", r.name)
		}
		if !base.Elem().Comparable() {
			return out, fmt.Errorf("%s requires comparable elements, got %v", r.name, base.Elem())
		}
		out.op = opUnique
		out.message = "must contain unique items"
	case "oneof", "email", "url", "uuid", "alpha", "alphanum", "numeric", "ascii", "startswith", "endswith", "contains",
		"ip", "ipv4", "ipv6", "cidr", "hostname", "fqdn", "datetime", "e164", "semver", "hexcolor", "lowercase", "uppercase", "excludes", "regexp",
		"ulid", "base64", "json", "mac", "timezone", "digits":
		if base.Kind() != reflect.String {
			return out, fmt.Errorf("%s needs a string field", r.name)
		}
		switch r.name {
		case "oneof":
			out.op = opOneOf
			out.options = strings.Fields(r.arg)
			if len(out.options) == 0 {
				return out, fmt.Errorf("oneof needs a space-separated list of options")
			}
			out.message = "must be one of " + strings.Join(out.options, ", ")
		case "startswith", "endswith", "contains", "excludes":
			if r.arg == "" {
				return out, fmt.Errorf("%s needs a string argument", r.name)
			}
			switch r.name {
			case "startswith":
				out.op = opStartsWith
			case "endswith":
				out.op = opEndsWith
			case "contains":
				out.op = opContains
			case "excludes":
				out.op = opExcludes
			}
			prefix := map[string]string{
				"startswith": "must start with ",
				"endswith":   "must end with ",
				"contains":   "must contain ",
				"excludes":   "must not contain ",
			}
			out.message = prefix[r.name] + strconv.Quote(r.arg)
		case "datetime":
			if r.arg == "" {
				return out, fmt.Errorf("datetime needs a layout argument")
			}
			out.op = opDatetime
			out.layout = r.arg
			if r.arg == "RFC3339" {
				out.layout = time.RFC3339
			}
			out.message = "must match datetime format " + r.arg
		case "digits":
			n, err := strconv.Atoi(r.arg)
			if err != nil || n <= 0 {
				return out, fmt.Errorf("digits needs a positive integer count")
			}
			out.op = opDigits
			out.length = n
			out.message = "must be exactly " + r.arg + " digits"
		case "regexp":
			if r.arg == "" {
				return out, fmt.Errorf("regexp needs a pattern argument")
			}
			re, err := regexp.Compile(r.arg)
			if err != nil {
				return out, fmt.Errorf("regexp has invalid pattern %q: %w", r.arg, err)
			}
			out.op = opRegexp
			out.re = re
			out.message = "must match pattern " + r.arg
		default:
			if r.arg != "" {
				return out, fmt.Errorf("%s takes no argument", r.name)
			}
			ops := map[string]ruleOp{
				"email":     opEmail,
				"url":       opURL,
				"uuid":      opUUID,
				"alpha":     opAlpha,
				"alphanum":  opAlphanum,
				"numeric":   opNumeric,
				"ascii":     opASCII,
				"ip":        opIP,
				"ipv4":      opIPv4,
				"ipv6":      opIPv6,
				"cidr":      opCIDR,
				"hostname":  opHostname,
				"fqdn":      opFQDN,
				"e164":      opE164,
				"semver":    opSemver,
				"hexcolor":  opHexcolor,
				"lowercase": opLowercase,
				"uppercase": opUppercase,
				"ulid":      opULID,
				"base64":    opBase64,
				"json":      opJSON,
				"mac":       opMAC,
				"timezone":  opTimezone,
			}
			out.op = ops[r.name]
			message := map[string]string{
				"email":     "must be a valid email address",
				"url":       "must be a valid HTTP or HTTPS URL",
				"uuid":      "must be a valid UUID",
				"alpha":     "must contain only letters",
				"alphanum":  "must contain only letters and digits",
				"numeric":   "must contain only digits",
				"ascii":     "must contain only ASCII characters",
				"ip":        "must be a valid IP address",
				"ipv4":      "must be a valid IPv4 address",
				"ipv6":      "must be a valid IPv6 address",
				"cidr":      "must be a valid CIDR block",
				"hostname":  "must be a valid hostname",
				"fqdn":      "must be a valid FQDN",
				"e164":      "must be a valid E.164 phone number",
				"semver":    "must be a valid semantic version",
				"hexcolor":  "must be a valid hex color",
				"lowercase": "must be lowercase",
				"uppercase": "must be uppercase",
				"ulid":      "must be a valid ULID",
				"base64":    "must be valid base64",
				"json":      "must be valid JSON",
				"mac":       "must be a valid MAC address",
				"timezone":  "must be a valid IANA time zone",
			}
			out.message = message[r.name]
		}
	case "eqfield", "nefield", "gtfield", "gtefield", "ltfield", "ltefield":
		if r.arg == "" {
			return out, fmt.Errorf("%s needs a sibling field name", r.name)
		}
		if parentType == nil || parentType.Kind() != reflect.Struct {
			return out, fmt.Errorf("%s requires struct parent context", r.name)
		}
		sf, ok := lookupStructFieldByName(parentType, r.arg)
		if !ok {
			return out, fmt.Errorf("%s references unknown or ambiguous field %q on %v", r.name, r.arg, parentType)
		}
		if !sf.IsExported() {
			return out, fmt.Errorf("%s target field %q must be exported", r.name, r.arg)
		}
		if len(self.index) > 0 && slices.Equal(sf.Index, self.index) || len(self.index) == 0 && sf.Name == self.Name {
			return out, fmt.Errorf("%s cannot reference itself (%s)", r.name, r.arg)
		}
		rhsBase := indirectType(sf.Type)
		if base != rhsBase {
			return out, fmt.Errorf("%s cannot compare %v with %s (%v)", r.name, t, r.arg, sf.Type)
		}
		switch r.name {
		case "eqfield", "nefield":
			if !base.Comparable() {
				return out, fmt.Errorf("%s requires comparable field type, got %v", r.name, base)
			}
		default:
			if !isOrderable(base) {
				return out, fmt.Errorf("%s requires orderable field type, got %v", r.name, base)
			}
		}
		out.op = opCrossField
		for at := sf.Type; at != rhsBase; at = at.Elem() {
			out.otherDeref++
		}
		out.otherIndex = sf.Index
		out.otherSingleIdx = singleIndex(sf.Index)
		targetName, _, _ := strings.Cut(sf.Tag.Get("json"), ",")
		if targetName == "" || targetName == "-" {
			targetName = sf.Name
		}
		out.otherName = targetName
		prefix := map[string]string{
			"eqfield":  "must equal ",
			"nefield":  "must not equal ",
			"gtfield":  "must be greater than ",
			"gtefield": "must be at least ",
			"ltfield":  "must be less than ",
			"ltefield": "must be at most ",
		}
		out.message = prefix[r.name] + out.otherName
	default:
		byType := rules[r.name]
		if byType == nil {
			return out, fmt.Errorf("unknown rule %q", r.name)
		}
		c, ok := byType[t]
		if ok {
			out.deref = 0
		} else if c, ok = byType[base]; !ok {
			types := make([]string, 0, len(byType))
			for typ := range byType {
				types = append(types, typ.String())
			}
			slices.Sort(types)
			return out, fmt.Errorf("the rule %q is for %s, not %v", r.name, strings.Join(types, ", "), t)
		}
		out.op = opCustom
		out.custom = c.check
	}
	return out, nil
}

// relativeTimeMessage phrases a now-relative bound for readers, so
// "after=now+24h" reads "must be more than 24h from now". The duration is
// shown as written in the tag, since time.Duration.String prints "24h0m0s".
func relativeTimeMessage(name, offset string, d time.Duration) string {
	span := strings.TrimLeft(offset, "+-")
	switch {
	case d == 0 && name == "before":
		return "must be in the past"
	case d == 0:
		return "must be in the future"
	case d < 0 && name == "before":
		return "must be more than " + span + " ago"
	case d < 0:
		return "must be after " + span + " ago"
	case name == "before":
		return "must be before " + span + " from now"
	default:
		return "must be more than " + span + " from now"
	}
}

func lookupStructFieldByName(t reflect.Type, name string) (reflect.StructField, bool) {
	type level struct {
		typ   reflect.Type
		index []int
	}
	cur := []level{{typ: t}}
	for len(cur) > 0 {
		var matches []reflect.StructField
		var next []level
		for _, item := range cur {
			for sf := range item.typ.Fields() {
				index := append(slices.Clone(item.index), sf.Index...)
				if sf.Name == name {
					sf.Index = index
					matches = append(matches, sf)
				}
				if sf.Anonymous && sf.Type.Kind() == reflect.Struct {
					next = append(next, level{typ: sf.Type, index: index})
				}
			}
		}
		if len(matches) == 1 {
			return matches[0], true
		}
		if len(matches) > 1 {
			return reflect.StructField{}, false
		}
		cur = next
	}
	return reflect.StructField{}, false
}

func isOrderable(t reflect.Type) bool {
	if t == timeT {
		return true
	}
	switch k := t.Kind(); {
	case k == reflect.String:
		return true
	case k >= reflect.Int && k <= reflect.Uintptr:
		return true
	case k == reflect.Float32 || k == reflect.Float64:
		return true
	}
	return false
}

func sized(t reflect.Type) string {
	switch k := t.Kind(); {
	case k == reflect.String:
		return "length"
	case k == reflect.Slice || k == reflect.Array:
		return "items"
	case k >= reflect.Int && k <= reflect.Uintptr || k == reflect.Float32 || k == reflect.Float64:
		return "number"
	}
	return ""
}
