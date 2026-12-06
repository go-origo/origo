package benchsrv

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"time"
)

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

var jsonStrictOpts = json.JoinOptions(jsonOpts, json.RejectUnknownMembers(true))

// MarshalJSONWrite encodes v to w using Go 1.27 encoding/json/v2 with duration string support.
func MarshalJSONWrite(w io.Writer, v any) error {
	return json.MarshalWrite(w, v, jsonOpts)
}

// UnmarshalJSONStrict decodes data into dst while rejecting unknown JSON fields.
func UnmarshalJSONStrict(data []byte, dst any) error {
	return json.Unmarshal(data, dst, jsonStrictOpts)
}

// WriteJSON encodes v as application/json with HTTP status.
func WriteJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = MarshalJSONWrite(w, v)
}

// WriteProblem encodes v as application/problem+json with HTTP status.
func WriteProblem(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/problem+json")
	w.WriteHeader(status)
	_ = MarshalJSONWrite(w, v)
}
