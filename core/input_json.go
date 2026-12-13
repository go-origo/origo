package core

import (
	"bytes"
	"encoding/json/jsontext"
	"slices"
	"strings"
	"sync"

	"github.com/go-origo/origo/internal/channel"
)

// ReadJSON reads a JSON object with only these fields. Channels use it.
func ReadJSON(key channel.Key, data []byte, fields []Field) (func(field string) (channel.Raw, bool, error), error) {
	return ReadJSONSet(key, data, NewFieldSet(fields))
}

// FieldSet stores the canonical names accepted in a JSON body.
type FieldSet struct{ names map[string]int }

// NewFieldSet indexes the given fields for reuse across requests.
func NewFieldSet(fields []Field) *FieldSet {
	set := &FieldSet{names: make(map[string]int, len(fields))}
	for _, f := range fields {
		if _, exists := set.names[f.Name]; f.Name != "" && !exists {
			set.names[f.Name] = len(set.names)
		}
	}
	return set
}

type objectDecoder struct {
	buf bytes.Buffer
	dec jsontext.Decoder
}

var objectDecoders = sync.Pool{New: func() any { return new(objectDecoder) }}

func noJSONField(string) (channel.Raw, bool, error) { return channel.Raw{}, false, nil }

func invalidJSONObject() error {
	return ChannelError(channel.Key{}, CategoryInvalid, "invalid_input", "the input must be a valid JSON object")
}

// JSONRequest returns channel.Request Read and CheckEmpty callbacks for a JSON
// object body. Data is decoded at most once, on first use; a JSON null counts
// as no input.
func JSONRequest(key channel.Key, data []byte, set *FieldSet) (read func(string) (channel.Raw, bool, error), checkEmpty func() error) {
	data = bytes.TrimSpace(data)
	if bytes.Equal(data, []byte("null")) {
		data = nil
	}
	var (
		get  func(string) (channel.Raw, bool, error)
		err  error
		done bool
	)
	read = func(field string) (channel.Raw, bool, error) {
		if !done {
			done = true
			get, err = ReadJSONSet(key, data, set)
		}
		if err != nil {
			return channel.Raw{}, false, err
		}
		return get(field)
	}
	checkEmpty = func() error {
		if done {
			return err
		}
		_, err := ReadJSONSet(key, data, nil)
		return err
	}
	return read, checkEmpty
}

// ReadJSONSet reads a JSON object and checks its keys against a precompiled field set.
func ReadJSONSet(_ channel.Key, data []byte, set *FieldSet) (func(field string) (channel.Raw, bool, error), error) {
	data = bytes.TrimSpace(data)
	if len(data) == 0 {
		return noJSONField, nil
	}
	if data[0] != '{' {
		return nil, invalidJSONObject()
	}
	d := objectDecoders.Get().(*objectDecoder)
	// A bytes.Buffer lets jsontext read directly from data.
	d.buf = *bytes.NewBuffer(data)
	d.dec.Reset(&d.buf, channel.JSONOptions())
	defer func() {
		d.buf = bytes.Buffer{}
		d.dec.Reset(&d.buf)
		objectDecoders.Put(d)
	}()
	if _, err := d.dec.ReadToken(); err != nil {
		return nil, invalidJSONObject()
	}
	var known map[string]int
	if set != nil {
		known = set.names
	}
	var values []jsontext.Value
	var storage []byte
	var bad []FieldError
	for d.dec.PeekKind() != '}' {
		key, err := d.dec.ReadToken()
		if err != nil {
			return nil, invalidJSONObject()
		}
		name := key.String()
		index, ok := known[name]
		raw, err := d.dec.ReadValue()
		if err != nil {
			return nil, invalidJSONObject()
		}
		if !ok {
			bad = append(bad, FieldError{name, "is not a known field"})
			continue
		}
		if values == nil {
			values = make([]jsontext.Value, len(known))
			// Keep values valid after the decoder is pooled and the caller reuses data.
			storage = make([]byte, 0, len(data))
		}
		start := len(storage)
		storage = append(storage, raw...)
		values[index] = storage[start:len(storage):len(storage)]
	}
	if _, err := d.dec.ReadToken(); err != nil || d.dec.InputOffset() != int64(len(data)) {
		return nil, invalidJSONObject()
	}
	if len(bad) != 0 {
		slices.SortFunc(bad, func(a, b FieldError) int { return strings.Compare(a.Field, b.Field) })
		return nil, ValidationErrors(bad...)
	}
	if values == nil {
		return noJSONField, nil
	}
	return func(field string) (channel.Raw, bool, error) {
		if i, ok := known[field]; ok && values[i] != nil {
			return channel.Raw{JSON: values[i]}, true, nil
		}
		return channel.Raw{}, false, nil
	}, nil
}

// Normal reports whether this channel reads the field as a normal value, with its json name.
func (f Field) Normal(ch string) bool {
	kind, _, _ := channel.Tag(f.Tag, ch)
	return f.Name != "" && kind != "header" && kind != "cookie" && kind != "flag"
}
