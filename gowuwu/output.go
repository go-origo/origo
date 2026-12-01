package gowuwu

import (
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"github.com/gowuwu/gowuwu/internal/channel"
)

// Output says which part of an output is the result, and which fields have a tag of HTTP.
type Output struct {
	Result   reflect.Type // nil without a result
	Headers  []Field      // Name is the header
	Statuses []int
	status   []int // its index
	index    []int // of the result. nil if it is the whole output
	err      error
}

var outputTypes cache[*Output]

func outputInfo(t reflect.Type) *Output { return outputTypes.get(t, readOutputType) }

// Output describes the output of the command.
func (c *Info) Output() *Output { return outputInfo(c.Out) }

// Of is the result inside an output.
func (o *Output) Of(out any) any {
	if o.index == nil {
		return out
	}
	return reflect.ValueOf(out).FieldByIndex(o.index).Interface()
}

// Status is the one that the command has chosen, or 0.
func (o *Output) Status(out any) int {
	if o.status == nil {
		return 0
	}
	return int(reflect.ValueOf(out).FieldByIndex(o.status).Int())
}

// Value is the value of one of Headers.
func (o *Output) Value(out any, f Field) reflect.Value {
	return reflect.ValueOf(out).FieldByIndex(f.index)
}

// readOutputType: either no field has a tag of HTTP or result, and everything is the result,
// or they all have one. Otherwise a forgotten tag could send a token to the client.
func readOutputType(t reflect.Type) *Output {
	whole := &Output{Result: t}
	if t == reflect.TypeFor[NoOutput]() {
		return &Output{}
	}
	if t.Kind() != reflect.Struct || !replyTags(t, false, map[reflect.Type]bool{}) {
		if replyTags(t, true, map[reflect.Type]bool{}) {
			whole.err = fmt.Errorf("%v has tags of a reply inside a list or another struct: they would be ignored", t)
		}
		return whole
	}
	o := &Output{}
	tagged := false
	var untagged []string
	var walk func(in reflect.Type, at []int)
	fail := func(f string, a ...any) { o.err = errors.Join(o.err, fmt.Errorf(f, a...)) }
	walk = func(in reflect.Type, at []int) {
		for f := range in.Fields() {
			index := append(slices.Clone(at), f.Index...)
			if err := channel.Check(f.Tag, channel.Output); err != nil {
				fail("%v.%s: %w", t, f.Name, err)
				continue
			}
			kind, value, isHTTP := channel.Tag(f.Tag, "http")
			result, isResult := f.Tag.Lookup("result")
			switch {
			case isHTTP && isResult || isResult && (result != "*" || tagged && o.Result != nil):
				fail("%v.%s: an output has only one result:\"*\", and nothing beside it", t, f.Name)
			case (isHTTP || isResult) && !f.IsExported():
				fail("%v.%s has a tag, so it must be exported", t, f.Name)
			case isResult:
				if replyTags(f.Type, true, map[reflect.Type]bool{}) {
					fail("%v.%s is the whole result, so the tags inside %v would be ignored", t, f.Name, f.Type)
				}
				o.Result, o.index, tagged = f.Type, index, true
			case kind == "status":
				if f.Type.Kind() != reflect.Int || o.status != nil {
					fail("%v.%s must be an int, and the only status", t, f.Name)
				}
				for s := range strings.SplitSeq(value, ",") {
					n, _ := strconv.Atoi(s)
					o.Statuses = append(o.Statuses, n)
				}
				o.status, tagged = index, true
			case isHTTP:
				o.Headers, tagged = append(o.Headers, Field{Name: value, Type: f.Type, Tag: f.Tag, index: index}), true
			case !f.IsExported() && !f.Anonymous || f.Tag.Get("json") == "-":
			case f.Anonymous && f.Type.Kind() == reflect.Struct && replyTags(f.Type, false, map[reflect.Type]bool{}):
				walk(f.Type, index)
			default:
				untagged = append(untagged, f.Name)
			}
		}
	}
	walk(t, nil)
	if len(untagged) > 0 {
		fail("%v.%s has no tag, but other fields do: add result:\"*\" if it is the result, or the tag of a channel", t, untagged[0])
	}
	return o
}

// replyTags reports whether t has tags of a reply. deep looks everywhere inside it too.
func replyTags(t reflect.Type, deep bool, seen map[reflect.Type]bool) bool {
	for deep && (t.Kind() == reflect.Pointer || t.Kind() == reflect.Slice || t.Kind() == reflect.Array || t.Kind() == reflect.Map) {
		t = t.Elem()
	}
	if t.Kind() != reflect.Struct || seen[t] {
		return false
	}
	seen[t] = true
	for f := range t.Fields() {
		_, isResult := f.Tag.Lookup("result")
		if isResult || channel.Tagged(f.Tag) || channel.Check(f.Tag, channel.Output) != nil ||
			(deep || f.Anonymous) && replyTags(f.Type, deep, seen) {
			return true
		}
	}
	return false
}
