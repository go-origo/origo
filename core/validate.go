package core

import (
	"cmp"
	"context"
	"fmt"
	"math"
	"net/mail"
	"net/netip"
	"net/url"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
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
	"ltefield": {},
}

const prereleaseIdentifier = `(?:0|[1-9][0-9]*|[0-9]*[A-Za-z-][0-9A-Za-z-]*)`

// Strict SemVer 2.0.0 without a leading "v" prefix.
var semverRule = sync.OnceValue(func() *regexp.Regexp {
	return regexp.MustCompile(`^(0|[1-9]\d*)\.(0|[1-9]\d*)\.(0|[1-9]\d*)(?:-` + prereleaseIdentifier + `(?:\.` + prereleaseIdentifier + `)*)?(?:\+[0-9A-Za-z-]+(?:\.[0-9A-Za-z-]+)*)?$`)
})

func isHexDigit(c byte) bool {
	return (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
}

func isUUID(s string) bool {
	if len(s) != 36 || s[8] != '-' || s[13] != '-' || s[18] != '-' || s[23] != '-' {
		return false
	}
	for i := range 36 {
		if i == 8 || i == 13 || i == 18 || i == 23 {
			continue
		}
		if !isHexDigit(s[i]) {
			return false
		}
	}
	return true
}

func isE164(s string) bool {
	if len(s) < 3 || len(s) > 16 || s[0] != '+' || s[1] < '1' || s[1] > '9' {
		return false
	}
	for i := 2; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func isHexcolor(s string) bool {
	switch len(s) {
	case 4, 5, 7, 9:
	default:
		return false
	}
	if s[0] != '#' {
		return false
	}
	for i := 1; i < len(s); i++ {
		if !isHexDigit(s[i]) {
			return false
		}
	}
	return true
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
		"ip", "ipv4", "ipv6", "cidr", "hostname", "fqdn", "datetime", "e164", "semver", "hexcolor", "lowercase", "uppercase", "excludes", "regexp":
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
			}
			out.op = ops[r.name]
			message := map[string]string{
				"email":     "must be a valid email address",
				"url":       "must be a valid URL",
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

func withinOp[T cmp.Ordered](op ruleOp, value, limit T) bool {
	switch op {
	case opMin, opGte:
		return value >= limit
	case opMax, opLte:
		return value <= limit
	case opGt:
		return value > limit
	case opLt:
		return value < limit
	default:
		return value == limit
	}
}

// checkStringRuneLen evaluates op(utf8.RuneCountInString(s), limit) in O(1)
// whenever len(s) alone uniquely determines the outcome. Because valid UTF-8
// runes take 1..4 bytes and each invalid byte counts as 1 RuneError,
// ceil(len(s)/4) <= utf8.RuneCountInString(s) <= len(s) holds unconditionally.
func checkStringRuneLen(op ruleOp, s string, limit int) bool {
	n := len(s)
	minRunes := 0
	if n > 0 {
		minRunes = (n-1)/4 + 1
	}
	switch op {
	case opMin, opGte:
		if minRunes >= limit {
			return true
		}
		if n < limit {
			return false
		}
		return utf8.RuneCountInString(s) >= limit
	case opMax, opLte:
		if n <= limit {
			return true
		}
		if minRunes > limit {
			return false
		}
		return utf8.RuneCountInString(s) <= limit
	case opGt:
		if minRunes > limit {
			return true
		}
		if n <= limit {
			return false
		}
		return utf8.RuneCountInString(s) > limit
	case opLt:
		if n < limit {
			return true
		}
		if minRunes >= limit {
			return false
		}
		return utf8.RuneCountInString(s) < limit
	default:
		if limit < minRunes || limit > n {
			return false
		}
		if minRunes == n {
			return true
		}
		return utf8.RuneCountInString(s) == limit
	}
}

func compareOrder[T cmp.Ordered](op string, a, b T) bool {
	switch op {
	case "eqfield":
		return a == b
	case "nefield":
		return a != b
	case "gtfield":
		return a > b
	case "gtefield":
		return a >= b
	case "ltfield":
		return a < b
	case "ltefield":
		return a <= b
	}
	return false
}

func isASCIILetter(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

func isAlpha(s string) bool {
	if s == "" {
		return false
	}
	for i := range len(s) {
		if !isASCIILetter(s[i]) {
			return false
		}
	}
	return true
}

func isAlphanum(s string) bool {
	if s == "" {
		return false
	}
	for i := range len(s) {
		c := s[i]
		if !isASCIILetter(c) && (c < '0' || c > '9') {
			return false
		}
	}
	return true
}

func isNumeric(s string) bool {
	if s == "" {
		return false
	}
	for i := range len(s) {
		c := s[i]
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

func isHostname(s string) bool {
	if s == "" || len(s) > 253 || s[len(s)-1] == '.' {
		return false
	}
	for label := range strings.SplitSeq(s, ".") {
		if label == "" || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for i := range len(label) {
			c := label[i]
			if !isASCIILetter(c) && (c < '0' || c > '9') && c != '-' {
				return false
			}
		}
	}
	return true
}

func isFQDN(s string) bool {
	if !isHostname(s) {
		return false
	}
	dot := strings.LastIndexByte(s, '.')
	if dot < 0 {
		return false
	}
	tld := s[dot+1:]
	if len(tld) < 2 {
		return false
	}
	if len(tld) > 4 && strings.EqualFold(tld[:4], "xn--") {
		return true
	}
	for i := range len(tld) {
		if !isASCIILetter(tld[i]) {
			return false
		}
	}
	return true
}

func (r *compiledRule) matches(v reflect.Value) bool {
	switch r.op {
	case opMin, opMax, opLen, opGt, opGte, opLt, opLte:
		switch r.bKind {
		case boundDuration:
			return withinOp(r.op, time.Duration(v.Int()), r.duration)
		case boundString:
			return checkStringRuneLen(r.op, v.String(), r.length)
		case boundLen:
			return withinOp(r.op, v.Len(), r.length)
		case boundInt:
			if r.hasIBound {
				return withinOp(r.op, v.Int(), r.iBound)
			}
			return withinOp(r.op, float64(v.Int()), r.number)
		case boundUint:
			if r.hasUBound {
				return withinOp(r.op, v.Uint(), r.uBound)
			}
			return withinOp(r.op, float64(v.Uint()), r.number)
		default:
			return withinOp(r.op, v.Float(), r.number)
		}
	case opUnique:
		n := v.Len()
		if n == 0 {
			return true
		}
		seen := make(map[any]struct{}, n)
		for i := range n {
			elem := v.Index(i)
			if !elem.Comparable() {
				return false
			}
			key := elem.Interface()
			if _, dup := seen[key]; dup {
				return false
			}
			seen[key] = struct{}{}
		}
		return true
	}
	s := v.String()
	switch r.op {
	case opOneOf:
		return slices.Contains(r.options, s)
	case opEmail:
		address, err := mail.ParseAddress(s)
		return err == nil && address.Address == s
	case opURL:
		u, err := url.Parse(s)
		return err == nil && u.IsAbs() && (u.Host != "" || u.Opaque != "" || u.Path != "") &&
			((u.Scheme != "http" && u.Scheme != "https") || u.Hostname() != "")
	case opUUID:
		return isUUID(s)
	case opAlpha:
		return isAlpha(s)
	case opAlphanum:
		return isAlphanum(s)
	case opNumeric:
		return isNumeric(s)
	case opASCII:
		return !strings.ContainsFunc(s, func(r rune) bool { return r > 127 })
	case opStartsWith:
		return strings.HasPrefix(s, r.arg)
	case opEndsWith:
		return strings.HasSuffix(s, r.arg)
	case opContains:
		return strings.Contains(s, r.arg)
	case opExcludes:
		return !strings.Contains(s, r.arg)
	case opIP:
		_, err := netip.ParseAddr(s)
		return err == nil
	case opIPv4:
		addr, err := netip.ParseAddr(s)
		return err == nil && addr.Is4()
	case opIPv6:
		addr, err := netip.ParseAddr(s)
		return err == nil && addr.Is6() && !addr.Is4In6()
	case opCIDR:
		_, err := netip.ParsePrefix(s)
		return err == nil
	case opHostname:
		return isHostname(s)
	case opFQDN:
		return isFQDN(s)
	case opDatetime:
		_, err := time.Parse(r.layout, s)
		return err == nil
	case opE164:
		return isE164(s)
	case opSemver:
		return semverRule().MatchString(s)
	case opHexcolor:
		return isHexcolor(s)
	case opLowercase:
		return s == strings.ToLower(s)
	case opUppercase:
		return s == strings.ToUpper(s)
	case opRegexp:
		return r.re.MatchString(s)
	}
	return false
}

func (r *compiledRule) matchesCrossField(lhs, rhs reflect.Value) bool {
	if lhs.Type() == timeT {
		t1 := lhs.Interface().(time.Time)
		t2 := rhs.Interface().(time.Time)
		return compareOrder(r.name, t1.Compare(t2), 0)
	}
	switch k := lhs.Kind(); {
	case k == reflect.String:
		return compareOrder(r.name, lhs.String(), rhs.String())
	case k >= reflect.Int && k <= reflect.Int64:
		return compareOrder(r.name, lhs.Int(), rhs.Int())
	case k >= reflect.Uint && k <= reflect.Uintptr:
		return compareOrder(r.name, lhs.Uint(), rhs.Uint())
	case k == reflect.Float32 || k == reflect.Float64:
		return compareOrder(r.name, lhs.Float(), rhs.Float())
	case k == reflect.Bool:
		switch r.name {
		case "eqfield":
			return lhs.Bool() == rhs.Bool()
		case "nefield":
			return lhs.Bool() != rhs.Bool()
		}
		return false
	default:
		switch r.name {
		case "eqfield":
			return lhs.Comparable() && rhs.Comparable() && lhs.Interface() == rhs.Interface()
		case "nefield":
			return lhs.Comparable() && rhs.Comparable() && lhs.Interface() != rhs.Interface()
		}
		return false
	}
}

func derefValue(v reflect.Value, n int) (reflect.Value, bool) {
	for range n {
		if !v.IsValid() || v.Kind() != reflect.Pointer || v.IsNil() {
			return reflect.Value{}, false
		}
		v = v.Elem()
	}
	if !v.IsValid() || (v.Kind() == reflect.Pointer && v.IsNil()) {
		return reflect.Value{}, false
	}
	return v, true
}

type fieldValidation struct {
	name      string
	index     []int
	singleIdx int
	rules     []compiledRule
	nested    *valueValidation
}

type valueValidation struct {
	fields   []fieldValidation
	elem     *valueValidation
	mayCycle bool
	building bool
}

func (s *shared) compileFieldValidation(t reflect.Type, f Field, seen map[reflect.Type]*valueValidation) (fieldValidation, error) {
	v := fieldValidation{name: f.Name, index: f.index, singleIdx: f.singleIdx}
	for _, r := range f.rules {
		c, err := compileRuleWithParent(t, f, r, s.rules)
		if err != nil {
			return v, fmt.Errorf("%v.%s: %w", t, f.Name, err)
		}
		v.rules = append(v.rules, c)
	}
	var err error
	v.nested, err = s.compileValueValidation(f.Type, seen)
	return v, err
}

func (s *shared) compileValueValidation(t reflect.Type, seen map[reflect.Type]*valueValidation) (*valueValidation, error) {
	if v, ok := seen[t]; ok {
		if v != nil && v.building {
			v.mayCycle = true
		}
		return v, nil
	}
	switch t.Kind() {
	case reflect.Pointer, reflect.Slice, reflect.Array, reflect.Map, reflect.Struct:
	default:
		return nil, nil
	}
	v := &valueValidation{building: true}
	seen[t] = v
	if t.Kind() != reflect.Struct {
		var err error
		v.elem, err = s.compileValueValidation(t.Elem(), seen)
		v.building = false
		if v.elem == nil {
			seen[t] = nil
			return nil, err
		}
		if t.Kind() == reflect.Pointer || t.Kind() == reflect.Map || v.elem.mayCycle {
			v.mayCycle = true
		}
		return v, err
	}
	var structMayCycle bool
	var err error
	v.fields, structMayCycle, err = s.compileStructValidation(t, t, nil, seen)
	v.building = false
	if len(v.fields) == 0 {
		seen[t] = nil
		return nil, err
	}
	if structMayCycle {
		v.mayCycle = true
	}
	return v, err
}

func (s *shared) compileStructValidation(root, t reflect.Type, at []int, seen map[reflect.Type]*valueValidation) ([]fieldValidation, bool, error) {
	var fields []fieldValidation
	mayCycle := false
	for sf := range t.Fields() {
		name, _, _ := strings.Cut(sf.Tag.Get("json"), ",")
		if name == "-" {
			continue
		}
		index := append(slices.Clone(at), sf.Index...)
		if sf.Anonymous && name == "" && sf.Type.Kind() == reflect.Struct {
			embedded, embCycle, err := s.compileStructValidation(root, sf.Type, index, seen)
			if err != nil {
				return nil, false, err
			}
			if embCycle {
				mayCycle = true
			}
			fields = append(fields, embedded...)
			continue
		}
		if !sf.IsExported() {
			continue
		}
		if name == "" {
			name = sf.Name
		}
		f := Field{Name: name, Type: sf.Type, index: index, singleIdx: singleIndex(index), rules: readRules(sf.Tag)}
		v, err := s.compileFieldValidation(root, f, seen)
		if err != nil {
			return nil, false, err
		}
		if v.nested != nil && v.nested.mayCycle {
			mayCycle = true
		}
		if len(v.rules) != 0 || v.nested != nil {
			fields = append(fields, v)
		}
	}
	return fields, mayCycle, nil
}

type pathSeg struct {
	field  string
	index  int // >= 0 formats as [index]; < 0 formats field (with leading dot when non-root)
	mapKey bool
}

func formatPath(path []pathSeg) string {
	if len(path) == 1 && path[0].index < 0 && !path[0].mapKey {
		return path[0].field
	}
	var b strings.Builder
	for i, seg := range path {
		if seg.mapKey {
			b.WriteByte('[')
			if seg.field == "" || strings.ContainsAny(seg.field, ".[]\"\\") {
				b.WriteString(strconv.Quote(seg.field))
			} else {
				b.WriteString(seg.field)
			}
			b.WriteByte(']')
			continue
		}
		if seg.index >= 0 {
			b.WriteByte('[')
			b.WriteString(strconv.Itoa(seg.index))
			b.WriteByte(']')
			continue
		}
		if i > 0 {
			b.WriteByte('.')
		}
		b.WriteString(seg.field)
	}
	return b.String()
}

const (
	maxValidationErrors = 64
	maxValidationDepth  = 64
)

type validationState struct {
	zeroInput *inputPlan
	bad       []FieldError
	active    map[validationVisit]struct{}
	passed    map[validationVisit]struct{}
}

func (p *inputChannel) validate(v reflect.Value, origin *Info) error {
	if len(p.validation) == 0 {
		return nil
	}
	var state validationState
	p.check(v, &state)
	return validationErrors(origin, state.bad...)
}

func (p *inputChannel) check(v reflect.Value, state *validationState) {
	if len(p.validation) == 0 {
		return
	}
	if !p.hasNested {
		var pathBuf [1]pathSeg
		for i := range p.validation {
			if len(state.bad) >= maxValidationErrors {
				break
			}
			f := &p.validation[i]
			pathBuf[0] = pathSeg{field: f.name, index: -1}
			f.check(v, pathBuf[:1], 0, state)
		}
		return
	}
	var pathBuf [8]pathSeg
	for i := range p.validation {
		if len(state.bad) >= maxValidationErrors {
			break
		}
		f := &p.validation[i]
		pathBuf[0] = pathSeg{field: f.name, index: -1}
		f.check(v, pathBuf[:1], 0, state)
	}
}

func isZeroValue(v reflect.Value) bool {
	switch k := v.Kind(); {
	case k == reflect.String:
		return v.Len() == 0
	case k >= reflect.Int && k <= reflect.Int64:
		return v.Int() == 0
	case k >= reflect.Uint && k <= reflect.Uintptr:
		return v.Uint() == 0
	case k == reflect.Bool:
		return !v.Bool()
	case k == reflect.Float32 || k == reflect.Float64:
		return v.Float() == 0
	case k == reflect.Pointer:
		return v.IsNil()
	default:
		return v.IsZero()
	}
}

func (f *fieldValidation) check(v reflect.Value, path []pathSeg, depth int, state *validationState) {
	if len(state.bad) >= maxValidationErrors {
		return
	}
	parent := v
	v = fieldAt(v, f.singleIdx, f.index)
	isPtr := v.Kind() == reflect.Pointer
	for i := range f.rules {
		r := &f.rules[i]
		switch r.op {
		case opRequired:
			if isZeroValue(v) {
				state.bad = append(state.bad, FieldError{formatPath(path), "is required"})
				return
			}
		case opOmitempty:
			if isZeroValue(v) {
				return
			}
		case opCustom:
			if state.zeroInput != nil {
				continue
			}
			value := v
			if r.deref != 0 || isPtr {
				var ok bool
				value, ok = derefValue(v, r.deref)
				if !ok {
					continue
				}
			}
			if err := r.custom(value.Interface(), r.arg); err != nil {
				state.bad = append(state.bad, FieldError{formatPath(path), err.Error()})
				return
			}
		case opCrossField:
			value := v
			if r.deref != 0 || isPtr {
				var ok bool
				value, ok = derefValue(v, r.deref)
				if !ok {
					continue
				}
			}
			if p := state.zeroInput; p != nil && depth == 0 && slices.ContainsFunc(p.resolvers, func(binding inputResolver) bool {
				index := binding.field.index
				return len(r.otherIndex) >= len(index) && slices.Equal(r.otherIndex[:len(index)], index)
			}) {
				continue
			}
			otherVal := fieldAt(parent, r.otherSingleIdx, r.otherIndex)
			if r.otherDeref != 0 || otherVal.Kind() == reflect.Pointer {
				var ok bool
				otherVal, ok = derefValue(otherVal, r.otherDeref)
				if !ok {
					continue
				}
			}
			if !r.matchesCrossField(value, otherVal) {
				state.bad = append(state.bad, FieldError{formatPath(path), r.message})
				return
			}
		default:
			value := v
			if r.deref != 0 || isPtr {
				var ok bool
				value, ok = derefValue(v, r.deref)
				if !ok {
					continue
				}
			}
			if !r.matches(value) {
				state.bad = append(state.bad, FieldError{formatPath(path), r.message})
				return
			}
		}
	}
	if f.nested != nil {
		f.nested.check(v, path, depth, state)
	}
}

type validationVisit struct {
	typ   reflect.Type
	ptr   uintptr
	len   int
	depth int
}

func (p *valueValidation) check(v reflect.Value, path []pathSeg, depth int, state *validationState) {
	if len(state.bad) >= maxValidationErrors {
		return
	}
	if depth >= maxValidationDepth {
		state.bad = append(state.bad, FieldError{formatPath(path), "exceeds maximum validation depth"})
		return
	}
	if !p.mayCycle {
		p.checkChildren(v, path, depth+1, state)
		return
	}
	switch v.Kind() {
	case reflect.Pointer, reflect.Slice, reflect.Map:
		if v.IsNil() {
			return
		}
		visit := validationVisit{typ: v.Type(), ptr: v.Pointer()}
		if v.Kind() == reflect.Slice {
			visit.len = v.Len()
		}
		if _, active := state.active[visit]; active {
			return
		}
		// A pass at one depth does not establish that the node fits at a deeper path.
		memo := visit
		memo.depth = depth
		if _, passed := state.passed[memo]; passed {
			return
		}
		if state.active == nil {
			state.active = make(map[validationVisit]struct{})
		}
		state.active[visit] = struct{}{}
		before := len(state.bad)
		p.checkChildren(v, path, depth+1, state)
		delete(state.active, visit)
		if len(state.bad) == before {
			if state.passed == nil {
				state.passed = make(map[validationVisit]struct{})
			}
			state.passed[memo] = struct{}{}
		}
	default:
		p.checkChildren(v, path, depth+1, state)
	}
}

func (p *valueValidation) checkChildren(v reflect.Value, path []pathSeg, depth int, state *validationState) {
	switch v.Kind() {
	case reflect.Pointer:
		p.elem.check(v.Elem(), path, depth, state)
	case reflect.Slice, reflect.Array:
		for i := range v.Len() {
			if len(state.bad) >= maxValidationErrors {
				break
			}
			p.elem.check(v.Index(i), append(path, pathSeg{index: i}), depth, state)
		}
	case reflect.Map:
		for _, entry := range sortedValidationEntries(v) {
			if len(state.bad) >= maxValidationErrors {
				break
			}
			p.elem.check(entry.value, append(path, pathSeg{field: entry.name, index: -1, mapKey: true}), depth, state)
		}
	case reflect.Struct:
		for i := range p.fields {
			if len(state.bad) >= maxValidationErrors {
				break
			}
			f := &p.fields[i]
			f.check(v, append(path, pathSeg{field: f.name, index: -1}), depth, state)
		}
	}
}

type validationEntry struct {
	name, order string
	value       reflect.Value
}

func sortedValidationEntries(v reflect.Value) []validationEntry {
	entries := make([]validationEntry, 0, v.Len())
	for key, value := range v.Seq2() {
		entry := validationEntry{value: value}
		if key.Kind() == reflect.String {
			entry.name = key.String()
		} else {
			k := key.Interface()
			entry.name = fmt.Sprint(k)
			entry.order = fmt.Sprintf("%T:%#v", k, k)
		}
		entries = append(entries, entry)
	}
	slices.SortFunc(entries, func(a, b validationEntry) int {
		if order := strings.Compare(a.name, b.name); order != 0 {
			return order
		}
		return strings.Compare(a.order, b.order)
	})
	return entries
}

func (p *inputChannel) validateHook(ctx context.Context, in inValidator, origin *Info) error {
	err := in.Validate(ctx)
	if err == nil {
		return nil
	}
	var bad []FieldError
	if !collectFieldErrors(err, &bad, origin) || len(bad) == 0 {
		return err
	}
	for i, field := range bad {
		for end := len(field.Field); end > 0; end = strings.LastIndexAny(field.Field[:end], ".[") {
			if shown := p.shown[field.Field[:end]]; shown != "" {
				bad[i].Field = shown + field.Field[end:]
				break
			}
		}
	}
	return validationErrors(origin, bad...)
}

func collectFieldErrors(err error, bad *[]FieldError, origin *Info) bool {
	switch e := err.(type) {
	case FieldError:
		*bad = append(*bad, e)
	case *FieldError:
		if e == nil {
			return false
		}
		*bad = append(*bad, *e)
	case *Error:
		if e == nil || !e.builtin || e.Category != CategoryInvalid || e.Code != "invalid_input" || len(e.Fields) == 0 || e.origin != nil && e.origin != origin {
			return false
		}
		*bad = append(*bad, e.Fields...)
	case interface{ Unwrap() []error }:
		for _, child := range e.Unwrap() {
			if child != nil && !collectFieldErrors(child, bad, origin) {
				return false
			}
		}
	case interface{ Unwrap() error }:
		return collectFieldErrors(e.Unwrap(), bad, origin)
	default:
		return false
	}
	return true
}
