package web

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"errors"
	"io"
	"net/http"
	"strconv"
	"sync"

	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/channel"
)

var statuses = map[core.Category]int{
	core.CategoryInvalid:         http.StatusBadRequest,
	core.CategoryUnauthenticated: http.StatusUnauthorized,
	core.CategoryForbidden:       http.StatusForbidden,
	core.CategoryNotFound:        http.StatusNotFound,
	core.CategoryConflict:        http.StatusConflict,
	core.CategoryLimited:         http.StatusTooManyRequests,
	core.CategoryInternal:        http.StatusInternalServerError,
	core.CategoryUnavailable:     http.StatusServiceUnavailable,
	core.CategoryTimeout:         http.StatusGatewayTimeout,
}

func statusOf(e *core.Error) int {
	if kind, value, _ := channel.Tag(e.Tag, "http"); kind == "status" {
		if n, err := strconv.Atoi(value); err == nil {
			return n
		}
	}
	if kind, ok := e.Kind(); ok && kind.HTTP != 0 {
		return kind.HTTP
	}
	if n, ok := statuses[e.Base()]; ok {
		return n
	}
	return http.StatusInternalServerError
}

type httpError struct {
	status        int
	code, message string
}

func (e *httpError) Error() string { return e.message }

func (e *endpoint) writeError(ctx context.Context, w http.ResponseWriter, err error) {
	e.writeErrorWithHeaders(ctx, w, err, nil)
}

func (e *endpoint) writeErrorWithHeaders(ctx context.Context, w http.ResponseWriter, err error, hdrs []channel.ResponseHeader) {
	buf := getBuffer()
	defer putBuffer(buf)
	status, pub := e.problem(ctx, buf, err)
	applyResponseHeaders(w, hdrs)
	if pub != nil {
		for _, f := range pub.Headers() {
			writeHeader(w, f.Name, pub.Value(f), f.Tag.Get("default"))
		}
	}
	w.Header()["Content-Type"] = contentTypeProblem
	if pub != nil && pub.Answer(channel.Key{}) != "" {
		w.Header()["Content-Type"] = contentTypeJSON
	}
	w.Header()["X-Content-Type-Options"] = nosniffHeader
	w.WriteHeader(status)
	_, _ = w.Write(buf.Bytes())
}

// problem encodes err into buf, as problem+json unless it is a core.AnswerError, and
// returns its status and public error.
func (e *endpoint) problem(ctx context.Context, buf *bytes.Buffer, err error) (int, *core.Error) {
	status, code, detail := http.StatusInternalServerError, core.Internal.Code, core.Internal.Message
	var pub *core.Error
	switch x := err.(type) {
	case *httpError:
		if x != nil {
			status, code, detail = x.status, x.code, x.message
		}
	case *core.Error:
		pub = x
	default:
		if x, ok := errors.AsType[*httpError](err); ok && x != nil {
			status, code, detail = x.status, x.code, x.message
		} else if p, ok := errors.AsType[*core.Error](err); ok {
			pub = p
		}
	}
	if pub != nil {
		if answer := pub.Answer(channel.Key{}); answer != "" {
			buf.WriteString(answer)
			return http.StatusOK, pub
		}
		code, detail = pub.Code, pub.Message
		var known bool
		if pub.Data != nil {
			if e.singleErrStatus != 0 && code == e.singleErrCode {
				status, known = e.singleErrStatus, true
			} else if e.errStatus != nil {
				status, known = e.errStatus[code]
			}
		}
		if !known {
			status = statusOf(pub)
		}
	}
	if err := encodeProblem(buf, status, code, detail, pub, true); err != nil {
		buf.Reset()
		if err := encodeProblem(buf, status, code, detail, pub, false); err != nil {
			e.cmd.ReportFailure(channel.Key{}, ctx, "http", "the error can't be JSON", err)
			buf.Reset()
			_ = encodeProblem(buf, http.StatusInternalServerError, core.Internal.Code, core.Internal.Message, nil, false)
			status, pub = http.StatusInternalServerError, nil
		}
	}
	return status, pub
}

var (
	problemEncOpt = jsontext.AllowDuplicateNames(true)
	encPool       = sync.Pool{New: func() any { return jsontext.NewEncoder(io.Discard, problemEncOpt) }}
)

func writeProblemField(enc *jsontext.Encoder, name string, value jsontext.Token) error {
	if err := enc.WriteToken(jsontext.String(name)); err != nil {
		return err
	}
	return enc.WriteToken(value)
}

func encodeProblemFast(buf *bytes.Buffer, status int, code, detail string, pub *core.Error, data bool) bool {
	if pub != nil && len(pub.Fields) > 0 {
		return false
	}
	var numBuf [24]byte
	buf.WriteString(`{"title":`)
	channel.AppendJSONString(buf, http.StatusText(status))
	buf.WriteString(`,"status":`)
	buf.Write(strconv.AppendInt(numBuf[:0], int64(status), 10))
	buf.WriteString(`,"code":`)
	channel.AppendJSONString(buf, code)
	buf.WriteString(`,"detail":`)
	channel.AppendJSONString(buf, detail)
	if pub != nil && data {
		if !pub.WriteBodyFast(channel.Key{}, buf) {
			return false
		}
	}
	buf.WriteString("}\n")
	return true
}

func encodeProblem(buf *bytes.Buffer, status int, code, detail string, pub *core.Error, data bool) error {
	if encodeProblemFast(buf, status, code, detail, pub, data) {
		return nil
	}
	buf.Reset()
	enc := encPool.Get().(*jsontext.Encoder)
	enc.Reset(buf, problemEncOpt)
	defer func() {
		enc.Reset(io.Discard)
		encPool.Put(enc)
	}()

	if err := enc.WriteToken(jsontext.BeginObject); err != nil {
		return err
	}
	if err := writeProblemField(enc, "title", jsontext.String(http.StatusText(status))); err != nil {
		return err
	}
	if err := writeProblemField(enc, "status", jsontext.Int(int64(status))); err != nil {
		return err
	}
	if err := writeProblemField(enc, "code", jsontext.String(code)); err != nil {
		return err
	}
	if err := writeProblemField(enc, "detail", jsontext.String(detail)); err != nil {
		return err
	}
	if pub != nil && len(pub.Fields) > 0 {
		if err := enc.WriteToken(jsontext.String("errors")); err != nil {
			return err
		}
		if err := channel.MarshalJSONEncode(enc, pub.Fields); err != nil {
			return err
		}
	}
	if pub != nil && data {
		if err := pub.WriteBody(enc); err != nil {
			return err
		}
	}
	return enc.WriteToken(jsontext.EndObject)
}
