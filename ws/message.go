package ws

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"errors"
	"log/slog"
	"net"
	"net/http"

	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/channel"
)

type request struct {
	ID     jsontext.Value `json:"id"`
	Method string         `json:"method"`
	Input  jsontext.Value `json:"input"`
}

var (
	errBadRequest    = core.ChannelError(channel.Key{}, core.CategoryInvalid, "bad_request", `a message is {"id": string or number, "method": string, "input": object}`)
	errUnknownMethod = core.ChannelError(channel.Key{}, core.CategoryNotFound, "unknown_method", "unknown method")
	errBusy          = core.ChannelError(channel.Key{}, core.CategoryLimited, "busy", "too many in-flight calls")
	errShuttingDown  = core.ChannelError(channel.Key{}, core.CategoryUnavailable, "shutting_down", "the server is shutting down")
	errDuplicateID   = core.ChannelError(channel.Key{}, core.CategoryInvalid, "duplicate_id", "a call with this id is still running")
	errBadCancel     = core.ChannelError(channel.Key{}, core.CategoryInvalid, "bad_request", `$cancel takes {"id": string or number}`)
)

// parseRequest decodes a call. On error, the returned request still carries a valid ID when it had one.
func parseRequest(msg []byte) (request, error) {
	var req request
	if err := channel.UnmarshalJSONStrict(msg, &req); err != nil {
		return request{}, errBadRequest
	}
	if k := req.ID.Kind(); len(req.ID) > 0 && k != '"' && k != '0' {
		return request{}, errBadRequest
	}
	if req.Method == "" {
		return req, errBadRequest
	}
	return req, nil
}

func (s *Server) request(r *http.Request, m *method, req request) channel.Request {
	read, checkEmpty := core.JSONRequest(channel.Key{}, req.Input, m.fieldSet)
	return channel.Request{
		Read:       read,
		CheckEmpty: checkEmpty,
		Outside: func(kind, name string) ([]string, bool) {
			var v []string
			switch kind {
			case "header":
				v = r.Header.Values(name)
			case "cookie":
				for _, c := range r.CookiesNamed(name) {
					v = append(v, c.Value)
				}
			}
			return v, len(v) > 0
		},
	}
}

func (s *Server) call(ctx context.Context, r *http.Request, m *method, req request) []byte {
	ctx = callContext(ctx)
	out, err := m.cmd.Run(channel.Key{}, ctx, "ws", s.request(r, m, req))
	if err != nil {
		return encodeError(req.ID, err)
	}
	result := []byte("null")
	if info := m.cmd.Output(); info.Result != nil {
		b, err := channel.MarshalJSON(info.Of(out))
		if err != nil {
			slog.ErrorContext(ctx, "the output can't be JSON", "command", m.cmd.String(), "error", err)
			return encodeError(req.ID, core.Internal)
		}
		result = b
	}
	return reply(req.ID, "output", result)
}

// callContext applies what HTTP middleware left for each call of the connection,
// such as session checking that its session still holds.
func callContext(ctx context.Context) context.Context {
	if f, ok := ctx.Value(channel.CallContextKey{}).(func(context.Context) context.Context); ok {
		return f(ctx)
	}
	return ctx
}

// stream writes each item as {"id","item"} and returns the final reply. write reports a
// dead connection, so Send fails and the command stops.
func (s *Server) stream(ctx context.Context, r *http.Request, m *method, req request, write func([]byte) bool) []byte {
	ctx = callContext(ctx)
	var badItem bool
	info := m.cmd.Output()
	// Send is serialized and write consumes the frame before returning.
	frame := bytes.NewBuffer(replyPrefix(req.ID, "item", 64))
	prefix := frame.Len()
	err := m.cmd.RunStream(channel.Key{}, ctx, "ws", s.request(r, m, req), func(item any) error {
		frame.Truncate(prefix)
		if err := channel.WriteResultJSON(frame, item, info.NoDuration); err != nil {
			slog.ErrorContext(ctx, "a stream item can't be JSON", "command", m.cmd.String(), "error", err)
			badItem = true
			return core.Internal
		}
		frame.WriteByte('}')
		if !write(frame.Bytes()) {
			return net.ErrClosed
		}
		return nil
	})
	if err != nil {
		return encodeError(req.ID, err)
	}
	if badItem {
		return encodeError(req.ID, core.Internal)
	}
	return reply(req.ID, "output", []byte("null"))
}

// cancelInput is the input of $cancel.
type cancelInput struct {
	ID jsontext.Value `json:"id"`
}

func parseCancel(input jsontext.Value) (string, error) {
	var in cancelInput
	if len(bytes.TrimSpace(input)) == 0 || channel.UnmarshalJSONStrict(input, &in) != nil {
		return "", errBadCancel
	}
	if k := in.ID.Kind(); k != '"' && k != '0' {
		return "", errBadCancel
	}
	return callKey(in.ID), nil
}

// callKey identifies an in-flight call by its id as sent, so "1" and 1 are different calls.
func callKey(id jsontext.Value) string {
	return string(bytes.TrimSpace(id))
}

func replyPrefix(id jsontext.Value, key string, size int) []byte {
	if len(id) == 0 {
		id = jsontext.Value("null")
	}
	b := make([]byte, 0, len(id)+len(key)+size+12)
	b = append(b, `{"id":`...)
	b = append(b, id...)
	b = append(b, `,"`...)
	b = append(b, key...)
	b = append(b, `":`...)
	return b
}

func reply(id jsontext.Value, key string, value []byte) []byte {
	b := replyPrefix(id, key, len(value))
	b = append(b, value...)
	return append(b, '}')
}

func encodeError(id jsontext.Value, err error) []byte {
	pub, ok := errors.AsType[*core.Error](err)
	if !ok || pub == nil {
		pub = core.Internal
	}
	body, encErr := errorBody(pub, true)
	if encErr != nil {
		if body, encErr = errorBody(pub, false); encErr != nil {
			body, _ = errorBody(core.Internal, false)
		}
	}
	return reply(id, "error", body)
}

func errorBody(pub *core.Error, data bool) ([]byte, error) {
	var buf bytes.Buffer
	enc := jsontext.NewEncoder(&buf)
	tokens := []jsontext.Token{
		jsontext.BeginObject,
		jsontext.String("category"), jsontext.String(string(pub.Category)),
		jsontext.String("code"), jsontext.String(pub.Code),
		jsontext.String("message"), jsontext.String(pub.Message),
	}
	if base := pub.Base(); base != pub.Category {
		tokens = append(tokens, jsontext.String("base"), jsontext.String(string(base)))
	}
	for _, t := range tokens {
		if err := enc.WriteToken(t); err != nil {
			return nil, err
		}
	}
	if len(pub.Fields) > 0 {
		if err := enc.WriteToken(jsontext.String("errors")); err != nil {
			return nil, err
		}
		if err := channel.MarshalJSONEncode(enc, pub.Fields); err != nil {
			return nil, err
		}
	}
	if data && pub.Data != nil {
		for _, step := range []func() error{
			func() error { return enc.WriteToken(jsontext.String("data")) },
			func() error { return enc.WriteToken(jsontext.BeginObject) },
			func() error { return pub.WriteBody(enc) },
			func() error { return enc.WriteToken(jsontext.EndObject) },
		} {
			if err := step(); err != nil {
				return nil, err
			}
		}
	}
	if err := enc.WriteToken(jsontext.EndObject); err != nil {
		return nil, err
	}
	return bytes.TrimSpace(buf.Bytes()), nil
}
