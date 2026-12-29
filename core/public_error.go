package core

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strconv"

	"github.com/go-origo/origo/internal/channel"
)

// public is what a channel gets. An unexpected error goes to report, or to the channel
// when it set one of the hooks.
func (c *Info) public(ctx context.Context, v *View, err error, onRawError func(error), onError func(context.Context, error)) error {
	bad, pub := c.translate(v, err)
	switch {
	case onError != nil:
		onError(ctx, err)
	case onRawError != nil:
		onRawError(err)
	case bad.msg != "":
		c.s.reportFailure(ctx, bad.msg, bad.err, bad.attrs...)
	}
	return pub
}

// Public returns what a client of the command may see of err, an error of CallJSON, and reports
// an unexpected one as a channel does. It is for a module that hands the error to somebody
// else than the caller, such as a language model.
func (c *Info) Public(_ channel.Key, ctx context.Context, err error) error {
	v, _ := c.viewPtr("")
	return c.public(withRunContext(ctx, c, "", channel.Request{}, v), v, err, nil, nil)
}

// unexpected is what report needs of an error that clients see as Internal.
type unexpected struct {
	msg   string
	err   error
	attrs []any
}

func (c *Info) translate(v *View, err error) (bad unexpected, pub error) {
	defer func() {
		if p := recover(); p != nil {
			bad, pub = unexpected{msg: "panic translating command error", err: newPanicError(p)}, Internal
		}
	}()
	switch x := err.(type) {
	case *Error:
		if x != nil && x.builtin {
			return c.translateBuiltin(x, err)
		}
	case *readError:
		if x != nil {
			return unexpected{}, x.error
		}
	case Failure:
		return translateFailure(v, x, err)
	default:
		// First, since a panic may wrap any of the others.
		if p, ok := errors.AsType[*PanicError](err); ok && p != nil {
			return unexpected{msg: "command panicked", err: err}, Internal
		}
		if bad, ok := errors.AsType[*Error](err); ok && bad != nil && bad.builtin {
			return c.translateBuiltin(bad, err)
		}
		if read, ok := errors.AsType[*readError](err); ok && read != nil {
			return unexpected{}, read.error
		}
		if f, ok := errors.AsType[Failure](err); ok {
			return translateFailure(v, f, err)
		}
	}
	return unexpected{msg: "command failed", err: err}, Internal
}

func (c *Info) translateBuiltin(e *Error, err error) (unexpected, error) {
	if e.origin == nil || e.origin == c {
		return unexpected{}, e
	}
	return unexpected{"nested command failed", err, []any{"origin", e.origin.String()}}, Internal
}

func translateFailure(v *View, f Failure, err error) (unexpected, error) {
	t := reflect.TypeOf(f)
	if t.Kind() == reflect.Pointer {
		if reflect.ValueOf(f).IsNil() {
			return unexpected{msg: "command returned a nil failure", err: fmt.Errorf("a nil %v", t)}, Internal
		}
		t = t.Elem()
	}
	var declared *Error
	if v.singleErr != nil && t == v.singleErrType {
		declared = v.singleErr
	} else {
		declared = v.errMap[t]
	}
	if declared != nil {
		e := *declared
		if !declared.defaultError {
			e.Message = f.Error()
		}
		e.Data = f
		return unexpected{}, &e
	}
	return unexpected{msg: "command failed", err: fmt.Errorf("%v isn't declared by the command, middleware or resolvers: %w", t, err)}, Internal
}

type readError struct{ error }

// Body lists the fields that belong in the public payload.
func (e *Error) Body() []Field {
	if e.typ == nil {
		return nil
	}
	return slices.Clone(e.typ.body)
}

// Headers lists the fields that belong in response headers.
func (e *Error) Headers() []Field {
	if e.typ == nil {
		return nil
	}
	return slices.Clone(e.typ.headers)
}

// Value retrieves a payload or header field from the original failure.
func (e *Error) Value(f Field) reflect.Value {
	return fieldAt(reflect.Indirect(reflect.ValueOf(e.Data)), f.singleIdx, f.index)
}

// WriteBodyFast appends simple primitive body fields as JSON object members (each prefixed with ',')
// directly into buf. Returns false if any field requires full JSON marshaling.
func (e *Error) WriteBodyFast(_ channel.Key, buf *bytes.Buffer) bool {
	if e.typ == nil || len(e.typ.body) == 0 {
		return true
	}
	if !e.typ.fastBody || e.Data == nil {
		return false
	}
	v := reflect.Indirect(reflect.ValueOf(e.Data))
	var numBuf [24]byte
	for _, f := range e.typ.body {
		buf.WriteByte(',')
		channel.AppendJSONString(buf, f.Name)
		buf.WriteByte(':')
		fv := fieldAt(v, f.singleIdx, f.index)
		switch k := f.Type.Kind(); {
		case k == reflect.String:
			channel.AppendJSONString(buf, fv.String())
		case k >= reflect.Int && k <= reflect.Int64:
			buf.Write(strconv.AppendInt(numBuf[:0], fv.Int(), 10))
		case k >= reflect.Uint && k <= reflect.Uint64:
			buf.Write(strconv.AppendUint(numBuf[:0], fv.Uint(), 10))
		case k == reflect.Bool:
			if fv.Bool() {
				buf.WriteString("true")
			} else {
				buf.WriteString("false")
			}
		}
	}
	return true
}

// WriteBody writes the fields of Body inside an open JSON object.
func (e *Error) WriteBody(enc *jsontext.Encoder) error {
	if e.typ == nil || len(e.typ.body) == 0 {
		return nil
	}
	v := reflect.Indirect(reflect.ValueOf(e.Data))
	for _, f := range e.typ.body {
		if err := enc.WriteToken(jsontext.String(f.Name)); err != nil {
			return err
		}
		if err := writeErrorBodyValue(enc, f.Type, fieldAt(v, f.singleIdx, f.index)); err != nil {
			return err
		}
	}
	return nil
}

func writeErrorBodyValue(enc *jsontext.Encoder, t reflect.Type, fv reflect.Value) error {
	if t.PkgPath() == "" {
		switch k := t.Kind(); {
		case k == reflect.String:
			return enc.WriteToken(jsontext.String(fv.String()))
		case k >= reflect.Int && k <= reflect.Int64:
			return enc.WriteToken(jsontext.Int(fv.Int()))
		case k >= reflect.Uint && k <= reflect.Uint64:
			return enc.WriteToken(jsontext.Uint(fv.Uint()))
		case k == reflect.Bool:
			return enc.WriteToken(jsontext.Bool(fv.Bool()))
		}
	}
	return channel.MarshalJSONEncode(enc, fv.Interface())
}
