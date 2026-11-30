package channel

import (
	"fmt"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// Use is where a tag can be.
type Use int

const (
	Input  Use = 1 << iota
	Output     // the output of a command
	Error      // the fields of an error
)

func (u Use) String() string {
	return map[Use]string{Input: "an input", Output: "an output", Error: "an error"}[u]
}

// kinds says what the tag of each channel can contain. A tag is of a channel only if its name
// is here. The core checks these tags even if the app doesn't have that channel.
var kinds = map[string]map[string]Use{
	"http": {"path": Input, "query": Input, "body": Input, "cookie": Input, "header": Input | Output | Error, "status": Output},
	"cli":  {"flag": Input},
	"mcp":  {"header": Input},
}

// Tag reads the tag of a channel: http:"header=Location" is a header called Location.
func Tag(t reflect.StructTag, channel string) (kind, value string, ok bool) {
	v, ok := t.Lookup(channel)
	if !ok || kinds[channel] == nil {
		return "", "", false
	}
	kind, value, _ = strings.Cut(v, "=")
	return kind, value, true
}

// Tagged reports whether the tag is of any channel.
func Tagged(t reflect.StructTag) bool {
	return slices.ContainsFunc(Names, func(c string) bool { _, _, ok := Tag(t, c); return ok })
}

// IsOutside reports whether a rule must get this field from the channel itself, and never
// from the command's input. One tag is enough, for any channel.
func IsOutside(t reflect.StructTag) bool {
	return slices.ContainsFunc(Names, func(c string) bool {
		kind, _, _ := Tag(t, c)
		return isOutside(kind)
	})
}

func isOutside(kind string) bool { return kind == "header" || kind == "cookie" || kind == "flag" }

var nameRule = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

// Check stops wrong tags. It also stops header:"X" and the like: without http: they would be
// the tags of some other library, and a rule's token would become a normal input.
func Check(t reflect.StructTag, use Use) error {
	for _, kind := range []string{"path", "query", "header", "cookie", "status", "body", "flag"} {
		if v, ok := t.Lookup(kind); ok {
			want := fmt.Sprintf("http:%q", strings.TrimSuffix(kind+"="+v, "="))
			switch {
			case kind == "flag":
				want = fmt.Sprintf("cli:%q", "flag="+v)
			case v == "*":
				want = `result:"*"`
			}
			return fmt.Errorf("%s:%q has no channel: write %s", kind, v, want)
		}
	}
	if v, ok := t.Lookup("result"); ok && (v != "*" || use != Output) {
		return fmt.Errorf("result:%q isn't valid in %v: result:\"*\" is only for the field of an output that is the whole result", v, use)
	}
	for _, c := range Names {
		kind, value, ok := Tag(t, c)
		if !ok {
			continue
		}
		tag, _ := t.Lookup(c)
		uses, known := kinds[c][kind]
		switch {
		case !known:
			return fmt.Errorf("%s:%q: %s has no %q", c, tag, c, kind)
		case uses&use == 0:
			return fmt.Errorf("%s:%q can't be in %v", c, tag, use)
		case kind == "status":
			for s := range strings.SplitSeq(value, ",") {
				if n, err := strconv.Atoi(s); err != nil || n < 200 || n > 399 {
					return fmt.Errorf("%s:%q: %q isn't a success status", c, tag, s)
				}
			}
		case kind == "body":
			if tag != "body" {
				return fmt.Errorf("%s:%q: use the json tag to rename a body field", c, tag)
			}
		case isOutside(kind) && value == "", strings.Contains(tag, "=") && !nameRule.MatchString(value):
			return fmt.Errorf("%s:%q: %s needs one name, such as %s:\"%s=name\"", c, tag, kind, c, kind)
		}
	}
	return nil
}
