package core

import (
	"cmp"
	"encoding/base64"
	"encoding/json/jsontext"
	"math"
	"net"
	"net/mail"
	"net/netip"
	"net/url"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"
)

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

// isULID accepts the 26-character Crockford base32 form, case-insensitively,
// whose first character keeps the 128-bit value in range.
func isULID(s string) bool {
	if len(s) != 26 || s[0] < '0' || s[0] > '7' {
		return false
	}
	for i := 1; i < len(s); i++ {
		c := s[i] | 0x20
		switch {
		case s[i] >= '0' && s[i] <= '9':
		case c >= 'a' && c <= 'z' && c != 'i' && c != 'l' && c != 'o' && c != 'u':
		default:
			return false
		}
	}
	return true
}

// isBase64 accepts canonical padded standard base64. The decoder skips CR and
// LF even in strict mode, so they are rejected here.
func isBase64(s string) bool {
	if s == "" || strings.ContainsAny(s, "\r\n") {
		return false
	}
	_, err := base64.StdEncoding.Strict().DecodeString(s)
	return err == nil
}

const maxCachedZones = 1024

var (
	knownZones     sync.Map
	knownZoneCount atomic.Int32
)

// isTimezone loads IANA names through time.LoadLocation. Only names that
// loaded are cached, and the cache is capped because case-insensitive
// filesystems accept many spellings of one zone.
func isTimezone(s string) bool {
	if s == "" || s == "Local" {
		return false
	}
	if _, ok := knownZones.Load(s); ok {
		return true
	}
	if _, err := time.LoadLocation(s); err != nil {
		return false
	}
	if knownZoneCount.Add(1) <= maxCachedZones {
		knownZones.Store(s, struct{}{})
	}
	return true
}

func isMultipleOf(r *compiledRule, v reflect.Value) bool {
	switch r.bKind {
	case boundDuration:
		return v.Int()%int64(r.duration) == 0
	case boundInt:
		return v.Int()%r.iBound == 0
	case boundUint:
		return v.Uint()%r.uBound == 0
	}
	f := v.Float()
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return false
	}
	q := f / r.number
	if math.IsInf(q, 0) {
		return false
	}
	// Decimal steps such as 0.1 have no exact binary form, so the quotient is
	// compared with a tolerance scaled to the field's precision.
	floor, rel := 1e-9, 1e-15
	if r.float32 {
		floor, rel = 1e-6, 5e-7
	}
	return math.Abs(q-math.Round(q)) <= math.Max(floor, rel*math.Abs(q))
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

// Common ASCII dot-atoms round-trip through mail.ParseAddress unchanged.
// Leave all other syntax, including quoted names and UTF-8, to net/mail.
func isEmail(s string) bool {
	local, domain, ok := strings.Cut(s, "@")
	if ok && simpleDotAtom(local) && simpleDotAtom(domain) {
		return true
	}
	address, err := mail.ParseAddress(s)
	return err == nil && address.Address == s
}

func simpleDotAtom(s string) bool {
	needAtom := true
	for i := range len(s) {
		c := s[i]
		switch {
		case isASCIILetter(c), '0' <= c && c <= '9', c == '-', c == '_', c == '+':
			needAtom = false
		case c == '.' && !needAtom:
			needAtom = true
		default:
			return false
		}
	}
	return !needAtom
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
	case opMultipleOf:
		return isMultipleOf(r, v)
	case opBefore, opAfter:
		t, ok := reflect.TypeAssert[time.Time](v)
		if !ok {
			return false
		}
		when := r.when
		if r.relative {
			when = time.Now().Add(r.duration)
		}
		if r.op == opBefore {
			return t.Before(when)
		}
		return t.After(when)
	}
	s := v.String()
	switch r.op {
	case opOneOf:
		return slices.Contains(r.options, s)
	case opEmail:
		return isEmail(s)
	case opURL:
		u, err := url.Parse(s)
		return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Hostname() != ""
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
	case opULID:
		return isULID(s)
	case opBase64:
		return isBase64(s)
	case opJSON:
		return jsontext.Value(s).IsValid()
	case opMAC:
		_, err := net.ParseMAC(s)
		return err == nil
	case opTimezone:
		return isTimezone(s)
	case opDigits:
		return len(s) == r.length && isNumeric(s)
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
