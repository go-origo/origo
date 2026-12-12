package core

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"runtime/debug"
	"slices"
	"strconv"

	"github.com/go-origo/origo/internal/channel"
)

// public is what a channel gets. An undeclared error is only in the log.
func (c *Info) public(ctx context.Context, ch string, v *View, err error, onRawError func(error)) (result error) {
	defer func() {
		if p := recover(); p != nil {
			if onRawError == nil {
				logError(ctx, "panic translating command error", "command", c.String(), slog.Group("panic", "value", p, "stack", string(debug.Stack())))
			}
			result = Internal
		}
	}()
	if onRawError != nil {
		onRawError(err)
	}
	switch x := err.(type) {
	case *Error:
		if x != nil && x.builtin {
			return c.publicBuiltin(ctx, ch, x, err, onRawError)
		}
	case *readError:
		if x != nil {
			return x.error
		}
	case *invocationPanic:
		if x != nil {
			if onRawError == nil {
				logError(ctx, "command panicked", "command", c.String(), "channel", ch,
					slog.Group("panic", "value", x.value, "stack", x.stack))
			}
			return Internal
		}
	case Failure:
		return c.publicFailure(ctx, ch, v, x, err, onRawError)
	default:
		if bad, ok := errors.AsType[*Error](err); ok && bad != nil && bad.builtin {
			return c.publicBuiltin(ctx, ch, bad, err, onRawError)
		}
		if read, ok := errors.AsType[*readError](err); ok && read != nil {
			return read.error
		}
		if p, ok := errors.AsType[*invocationPanic](err); ok && p != nil {
			if onRawError == nil {
				logError(ctx, "command panicked", "command", c.String(), "channel", ch,
					slog.Group("panic", "value", p.value, "stack", p.stack))
			}
			return Internal
		}
		if f, ok := errors.AsType[Failure](err); ok {
			return c.publicFailure(ctx, ch, v, f, err, onRawError)
		}
	}
	if onRawError == nil {
		logError(ctx, "command failed", "command", c.String(), "channel", ch, "error", err)
	}
	return Internal
}

func (c *Info) publicBuiltin(ctx context.Context, ch string, bad *Error, err error, onRawError func(error)) error {
	if bad.origin == nil || bad.origin == c {
		return bad
	}
	if onRawError == nil {
		logError(ctx, "nested command failed", "command", c.String(), "channel", ch,
			"origin", bad.origin.String(), "error", err)
	}
	return Internal
}

func (c *Info) publicFailure(ctx context.Context, ch string, v *View, f Failure, origErr error, onRawError func(error)) error {
	t := reflect.TypeOf(f)
	if t.Kind() == reflect.Pointer {
		if reflect.ValueOf(f).IsNil() {
			if onRawError == nil {
				logError(ctx, "command returned a nil failure", "command", c.String(), "channel", ch, "type", t)
			}
			return Internal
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
		return &e
	}
	if onRawError == nil {
		logError(ctx, "command failed", "command", c.String(), "channel", ch,
			"error", fmt.Errorf("%v isn't declared by the command, middleware or resolvers: %w", t, origErr))
	}
	return Internal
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

// logError tags the entry with the request ID when there is one, so a client's
// generic internal error can be matched to the logged cause.
func logError(ctx context.Context, msg string, args ...any) {
	if id := channel.RequestID(ctx); id != "" {
		args = append(args, "request_id", id)
	}
	slog.ErrorContext(ctx, msg, args...)
}
