package channel

import (
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"unicode"
)

// Use classifies where a struct tag appears so channel tags can be validated
// even for channels that are not currently attached to the App.
type Use int

const (
	// Input marks fields inside command, middleware, or resolver input structs.
	Input Use = 1 << iota
	// Output marks fields inside command output structs.
	Output
	// Error marks payload/header fields inside Failure error structs.
	Error
	// ErrorStatus marks the embedded origo category field inside Failure error structs.
	ErrorStatus
)

var kinds = map[string]map[string]Use{
	"http": {
		"path":   Input,
		"query":  Input,
		"body":   Input,
		"cookie": Input,
		"header": Input | Output | Error,
		"status": Output | ErrorStatus,
	},
	"cli":   {"flag": Input},
	"mcp":   {"header": Input},
	"cron":  {},
	"ws":    {"header": Input, "cookie": Input},
	"grpc":  {"field": Input | Output, "header": Input},
	"queue": {},
}

// Names lists every built-in channel name.
var Names = []string{"http", "cli", "mcp", "cron", "ws", "grpc", "queue"}

// Tag parses a channel tag such as `http:"header=Location"` into its kind and
// optional target name.
func Tag(t reflect.StructTag, ch string) (kind, value string, ok bool) {
	v, ok := t.Lookup(ch)
	kind, value, _ = strings.Cut(v, "=")
	return kind, value, ok
}

// Tagged reports whether t carries a tag for any known channel.
func Tagged(t reflect.StructTag) bool {
	return slices.ContainsFunc(Names, func(ch string) bool {
		_, ok := t.Lookup(ch)
		return ok
	})
}

// IsOutside reports whether any channel reads the field exclusively from an
// external transport mechanism (header, cookie, or flag).
func IsOutside(t reflect.StructTag) bool {
	return slices.ContainsFunc(Names, func(ch string) bool {
		kind, _, _ := Tag(t, ch)
		return kind == "header" || kind == "cookie" || kind == "flag"
	})
}

// GRPCBinaryHeader reports whether a field binds raw binary gRPC metadata.
func GRPCBinaryHeader(tag reflect.StructTag) bool {
	kind, name, _ := Tag(tag, "grpc")
	return kind == "header" && strings.HasSuffix(strings.ToLower(name), "-bin")
}

func isASCIILetter(b byte) bool {
	return (b >= 'A' && b <= 'Z') || (b >= 'a' && b <= 'z')
}

func isNameChar(b byte) bool {
	return isASCIILetter(b) || (b >= '0' && b <= '9') || b == '_' || b == '-'
}

func isValidName(s string) bool {
	if s == "" {
		return false
	}
	for i := range len(s) {
		if !isNameChar(s[i]) {
			return false
		}
	}
	return true
}

func isValidGRPCHeader(s string) bool {
	if s == "" {
		return false
	}
	for i := range len(s) {
		if b := s[i]; !isNameChar(b) && b != '.' {
			return false
		}
	}
	return true
}

func isValidFlag(s string) bool {
	if s == "" || !isASCIILetter(s[0]) {
		return false
	}
	for i := 1; i < len(s); i++ {
		if !isNameChar(s[i]) {
			return false
		}
	}
	return true
}

// Check validates channel tags on a struct field against the permitted usage
// context, regardless of which channels are configured on the App.
func Check(t reflect.StructTag, use Use) error {
	for _, kind := range []string{"path", "query", "header", "cookie", "status", "body", "flag"} {
		if v, ok := t.Lookup(kind); ok {
			return fmt.Errorf("%s:%q has no channel: write it as http:\"%s=...\", or cli:\"flag=...\"", kind, v, kind)
		}
	}
	for _, ch := range Names {
		tag, ok := t.Lookup(ch)
		if !ok {
			continue
		}
		kind, value, hasEq := strings.Cut(tag, "=")
		allowed, known := kinds[ch][kind]
		switch {
		case !known:
			return fmt.Errorf("%s:%q: %s has no %q", ch, tag, ch, kind)
		case allowed&use == 0:
			return fmt.Errorf("%s:%q can't be here", ch, tag)
		case kind == "status":
			var seen [8]int
			seenCount := 0
			for s := range strings.SplitSeq(value, ",") {
				n, err := strconv.Atoi(s)
				if err != nil || n < 200 || n > 599 || (use == ErrorStatus) != (n >= 400) || (use == ErrorStatus && s != value) {
					return fmt.Errorf("%s:%q: wrong status %q", ch, tag, s)
				}
				if slices.Contains(seen[:seenCount], n) {
					return fmt.Errorf("%s:%q: duplicate status %d", ch, tag, n)
				}
				if seenCount < len(seen) {
					seen[seenCount] = n
					seenCount++
				}
			}
		case kind == "body" && hasEq:
			return fmt.Errorf("%s:%q: body has no name: use the json tag", ch, tag)
		case hasEq && value == "":
			return fmt.Errorf("%s:%q needs a non-empty name after '='", ch, tag)
		case kind == "field":
			// Protobuf field numbers: 1..2^29-1, excluding the 19000-19999 range reserved by protobuf.
			n, err := strconv.Atoi(value)
			if err != nil || n < 1 || n > 1<<29-1 || (n >= 19000 && n <= 19999) {
				return fmt.Errorf("%s:%q needs a protobuf field number (1 to 536870911, not 19000-19999)", ch, tag)
			}
		case ch == "grpc" && kind == "header":
			if !isValidGRPCHeader(value) {
				return fmt.Errorf("%s:%q needs a valid gRPC metadata name", ch, tag)
			}
		case kind == "flag" && !isValidFlag(value):
			return fmt.Errorf("%s:%q needs a valid flag name starting with a letter", ch, tag)
		case value == "" && (kind == "header" || kind == "cookie"),
			value != "" && kind != "flag" && !isValidName(value):
			return fmt.Errorf("%s:%q needs a valid name", ch, tag)
		}
	}
	return nil
}

// PathParam parses a single HTTP route segment like `{id}` or `{rest...}` into
// its parameter name and catch-all flag. It supports Unicode letters and digits
// after the leading letter or underscore, matching Go identifier rules.
func PathParam(segment string) (name string, wildcard bool, ok bool) {
	if !strings.HasPrefix(segment, "{") || !strings.HasSuffix(segment, "}") {
		return "", false, false
	}
	raw := segment[1 : len(segment)-1]
	name, wildcard = strings.CutSuffix(raw, "...")
	if name == "" {
		return "", false, false
	}
	for i, r := range name {
		if r != '_' && !unicode.IsLetter(r) && (i == 0 || !unicode.IsDigit(r)) {
			return "", false, false
		}
	}
	return name, wildcard, true
}
