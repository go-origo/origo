package benchsrv

import (
	"bytes"
	jsonv1 "encoding/json"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"io"
	"math"
	"mime"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

const maxPooledBufCap = 256 << 10

var bufPool = sync.Pool{New: func() any { return new(bytes.Buffer) }}

func getBuffer() *bytes.Buffer {
	b := bufPool.Get().(*bytes.Buffer)
	b.Reset()
	return b
}

func putBuffer(b *bytes.Buffer) {
	if b.Cap() <= maxPooledBufCap {
		bufPool.Put(b)
	}
}

func noopRelease() {}

var jsonOpts = json.JoinOptions(
	json.WithMarshalers(json.MarshalToFunc(func(enc *jsontext.Encoder, d time.Duration) error {
		return enc.WriteToken(jsontext.String(d.String()))
	})),
	json.WithUnmarshalers(json.UnmarshalFromFunc(func(dec *jsontext.Decoder, d *time.Duration) error {
		switch dec.PeekKind() {
		case '"':
			tok, err := dec.ReadToken()
			if err != nil {
				return err
			}
			parsed, err := time.ParseDuration(tok.String())
			if err != nil {
				return err
			}
			*d = parsed
			return nil
		default:
			if err := dec.SkipValue(); err != nil {
				return err
			}
			return errors.New("duration must be a JSON string")
		}
	})),
)

var (
	jsonStrictOpts      = json.JoinOptions(jsonOpts, json.RejectUnknownMembers(true))
	jsonStrictPlainOpts = json.RejectUnknownMembers(true)
)

// MarshalJSONWrite encodes v to w using Go 1.27 encoding/json/v2 with duration string support.
func MarshalJSONWrite(w io.Writer, v any) error {
	return json.MarshalWrite(w, v, jsonOpts)
}

// UnmarshalJSONStrict decodes data into dst while rejecting unknown JSON fields.
func UnmarshalJSONStrict(data []byte, dst any) error {
	return json.Unmarshal(data, dst, jsonStrictOpts)
}

// UnmarshalJSONStrictPlain decodes data into dst while rejecting unknown JSON fields,
// without custom time.Duration unmarshalers.
func UnmarshalJSONStrictPlain(data []byte, dst any) error {
	return json.Unmarshal(data, dst, jsonStrictPlainOpts)
}

// DecodeJSONStrictV1 decodes a single JSON value from data into dst using
// encoding/json v1 with unknown fields and trailing data rejected.
func DecodeJSONStrictV1(data []byte, dst any) error {
	dec := jsonv1.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	var trailing any
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		if err == nil {
			return errors.New("unexpected trailing JSON data")
		}
		return err
	}
	return nil
}

// ReadJSONBody enforces JSON Content-Type and maxBytes, returning the body bytes
// and a release callback for any pooled buffer. On failure it returns the HTTP
// status code (415, 413, or 400) and error.
func ReadJSONBody(w http.ResponseWriter, r *http.Request, maxBytes int64) ([]byte, func(), int, error) {
	var ct string
	if ctVals := r.Header["Content-Type"]; len(ctVals) > 0 {
		ct = ctVals[0]
	}
	if ct != "application/json" {
		kind, _, err := mime.ParseMediaType(ct)
		if err != nil || (kind != "application/json" && !strings.HasSuffix(kind, "+json")) {
			return nil, nil, http.StatusUnsupportedMediaType, errors.New("content-type must be application/json")
		}
	}
	if r.Body == nil {
		return nil, nil, http.StatusBadRequest, errors.New("empty request body")
	}

	var (
		buf     *bytes.Buffer
		release = noopRelease
	)
	cl := r.ContentLength
	if cl > maxPooledBufCap-bytes.MinRead && cl <= maxBytes && cl <= int64(math.MaxInt-bytes.MinRead) {
		buf = bytes.NewBuffer(make([]byte, 0, int(cl)+bytes.MinRead))
	} else {
		buf = getBuffer()
		release = func() { putBuffer(buf) }
		if cl > 0 && cl <= maxBytes && cl <= int64(maxPooledBufCap-bytes.MinRead) {
			if want := int(cl) + bytes.MinRead; buf.Cap() < want {
				buf.Grow(want)
			}
		}
	}

	if _, err := buf.ReadFrom(http.MaxBytesReader(w, r.Body, maxBytes)); err != nil {
		release()
		if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
			return nil, nil, http.StatusRequestEntityTooLarge, errors.New("request body too large")
		}
		return nil, nil, http.StatusBadRequest, err
	}
	return buf.Bytes(), release, 0, nil
}

func writeBufferedJSON(w http.ResponseWriter, status int, contentType string, v any, plain bool) {
	buf := getBuffer()
	defer putBuffer(buf)
	var err error
	if plain {
		err = json.MarshalWrite(buf, v)
	} else {
		err = json.MarshalWrite(buf, v, jsonOpts)
	}
	if err != nil {
		http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
		return
	}
	payload := buf.Bytes()
	w.Header().Set("Content-Type", contentType)
	if len(payload) > 4096 && len(w.Header()["Content-Length"]) == 0 {
		w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
	}
	w.WriteHeader(status)
	_, _ = w.Write(payload)
}

// WriteJSON encodes v as application/json with HTTP status.
func WriteJSON(w http.ResponseWriter, status int, v any) {
	writeBufferedJSON(w, status, "application/json", v, false)
}

// WriteJSONPlain encodes v as application/json with HTTP status without custom
// time.Duration marshalers.
func WriteJSONPlain(w http.ResponseWriter, status int, v any) {
	writeBufferedJSON(w, status, "application/json", v, true)
}

// WriteProblem encodes v as application/problem+json with HTTP status.
func WriteProblem(w http.ResponseWriter, status int, v any) {
	writeBufferedJSON(w, status, "application/problem+json", v, false)
}
