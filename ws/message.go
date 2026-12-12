package ws

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"errors"
	"log/slog"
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

func (s *Server) call(ctx context.Context, r *http.Request, m *method, req request) []byte {
	in := bytes.TrimSpace(req.Input)
	if bytes.Equal(in, []byte("null")) {
		in = nil
	}
	var (
		read     func(string) (channel.Raw, bool, error)
		readErr  error
		readOnce bool
	)
	out, err := m.cmd.Run(channel.Key{}, ctx, "ws", channel.Request{
		Read: func(field string) (channel.Raw, bool, error) {
			if !readOnce {
				readOnce = true
				read, readErr = core.ReadJSONSet(channel.Key{}, in, m.fieldSet)
			}
			if readErr != nil {
				return channel.Raw{}, false, readErr
			}
			return read(field)
		},
		CheckEmpty: func() error {
			if readOnce {
				return readErr
			}
			_, err := core.ReadJSONSet(channel.Key{}, in, nil)
			return err
		},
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
	})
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

func reply(id jsontext.Value, key string, value []byte) []byte {
	if len(id) == 0 {
		id = jsontext.Value("null")
	}
	b := make([]byte, 0, len(id)+len(key)+len(value)+12)
	b = append(b, `{"id":`...)
	b = append(b, id...)
	b = append(b, `,"`...)
	b = append(b, key...)
	b = append(b, `":`...)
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
