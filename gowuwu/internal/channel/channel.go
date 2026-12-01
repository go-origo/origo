// Package channel has what only gowuwu's own channels can use: nobody else can import it.
package channel

import (
	"fmt"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// Key is asked by the methods that only channels can have or call.
type Key struct{}

// Raw is a value as a channel received it: JSON or plain text.
type Raw struct {
	JSON []byte
	Text []string
}

// Request is how a channel gives the data of one call.
type Request struct {
	Read    func(field string) (Raw, bool, error)    // the normal input
	Outside func(kind, name string) ([]string, bool) // headers, cookies and flags
}

// Use is where a tag can be.
type Use int

const (
	Input Use = 1 << iota
	Output
	Error       // the fields of an error
	ErrorStatus // the embedded part of an error, such as gowuwu.Forbidden
)

var kinds = map[string]map[string]Use{
	"http": {"path": Input, "query": Input, "body": Input, "cookie": Input, "header": Input | Output | Error, "status": Output | ErrorStatus},
	"cli":  {"flag": Input},
	"mcp":  {"header": Input},
}

// Names are the channels with tags.
var Names = []string{"http", "cli", "mcp"}

// Tag reads the tag of a channel: http:"header=Location" is a header called Location.
func Tag(t reflect.StructTag, ch string) (kind, value string, ok bool) {
	v, ok := t.Lookup(ch)
	kind, value, _ = strings.Cut(v, "=")
	return kind, value, ok
}

// Tagged reports whether any channel has a tag here.
func Tagged(t reflect.StructTag) bool {
	return slices.ContainsFunc(Names, func(ch string) bool { _, ok := t.Lookup(ch); return ok })
}

// IsOutside reports whether any channel reads this field outside its normal input.
func IsOutside(t reflect.StructTag) bool {
	return slices.ContainsFunc(Names, func(ch string) bool {
		kind, _, _ := Tag(t, ch)
		return kind == "header" || kind == "cookie" || kind == "flag"
	})
}

var nameRule = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

// Check finds wrong tags, even for a channel that the app doesn't have.
func Check(t reflect.StructTag, use Use) error {
	for _, kind := range []string{"path", "query", "header", "cookie", "status", "body", "flag"} {
		if v, ok := t.Lookup(kind); ok {
			return fmt.Errorf("%s:%q has no channel: write it as http:\"%s=...\", or cli:\"flag=...\"", kind, v, kind)
		}
	}
	for _, ch := range Names {
		kind, value, ok := Tag(t, ch)
		if !ok {
			continue
		}
		tag, _ := t.Lookup(ch)
		allowed, known := kinds[ch][kind]
		switch {
		case !known:
			return fmt.Errorf("%s:%q: %s has no %q", ch, tag, ch, kind)
		case allowed&use == 0:
			return fmt.Errorf("%s:%q can't be here", ch, tag)
		case kind == "status":
			for s := range strings.SplitSeq(value, ",") {
				n, err := strconv.Atoi(s)
				if err != nil || n < 200 || n > 599 || (use == ErrorStatus) != (n >= 400) || use == ErrorStatus && s != value {
					return fmt.Errorf("%s:%q: wrong status %q", ch, tag, s)
				}
			}
		case kind == "body" && strings.Contains(tag, "="):
			return fmt.Errorf("%s:%q: body has no name: use the json tag", ch, tag)
		case value == "" && (kind == "header" || kind == "cookie" || kind == "flag"),
			value != "" && !nameRule.MatchString(value):
			return fmt.Errorf("%s:%q needs a valid name", ch, tag)
		}
	}
	return nil
}
