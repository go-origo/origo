package channel

import (
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"io"
	"math"
	"time"
	"unicode/utf8"
)

var jsonOpts = json.JoinOptions(
	json.WithMarshalers(json.MarshalToFunc(func(enc *jsontext.Encoder, d time.Duration) error {
		return enc.WriteToken(jsontext.String(d.String()))
	})),
	json.WithUnmarshalers(json.UnmarshalFromFunc(func(dec *jsontext.Decoder, d *time.Duration) error {
		switch dec.PeekKind() {
		case 'n':
			if _, err := dec.ReadToken(); err != nil {
				return err
			}
			*d = 0
			return nil
		case '"':
			raw, err := dec.ReadValue()
			if err != nil {
				return err
			}
			if len(raw) >= 2 && raw[0] == '"' && raw[len(raw)-1] == '"' && bytes.IndexByte(raw[1:len(raw)-1], '\\') < 0 {
				if parsed, ok := parseDurationBytes(raw[1 : len(raw)-1]); ok {
					*d = parsed
					return nil
				}
			}
			var s string
			if err := json.Unmarshal(raw, &s); err != nil {
				return err
			}
			parsed, err := time.ParseDuration(s)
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

// JSONOptions returns the shared encoding/json/v2 options used across core and
// all channels (notably adding Go duration string support for time.Duration).
func JSONOptions() json.Options {
	return jsonOpts
}

func withJSONOpts(opts []json.Options) []json.Options {
	all := make([]json.Options, 1+len(opts))
	all[0] = jsonOpts
	copy(all[1:], opts)
	return all
}

// MarshalJSON encodes v using encoding/json/v2 with shared framework JSONOptions.
func MarshalJSON(v any, opts ...json.Options) ([]byte, error) {
	if len(opts) == 0 {
		return json.Marshal(v, jsonOpts)
	}
	return json.Marshal(v, withJSONOpts(opts)...)
}

// MarshalJSONWrite encodes v to w using encoding/json/v2 with shared framework JSONOptions.
func MarshalJSONWrite(w io.Writer, v any, opts ...json.Options) error {
	if len(opts) == 0 {
		return json.MarshalWrite(w, v, jsonOpts)
	}
	return json.MarshalWrite(w, v, withJSONOpts(opts)...)
}

// MarshalJSONWritePlain encodes v to w using encoding/json/v2 without custom duration marshalers.
// Callers may use it only when v's static type graph cannot contain time.Duration.
func MarshalJSONWritePlain(w io.Writer, v any) error {
	return json.MarshalWrite(w, v)
}

// MarshalJSONEncode encodes v to enc using encoding/json/v2 with shared framework JSONOptions.
func MarshalJSONEncode(enc *jsontext.Encoder, v any, opts ...json.Options) error {
	if len(opts) == 0 {
		return json.MarshalEncode(enc, v, jsonOpts)
	}
	return json.MarshalEncode(enc, v, withJSONOpts(opts)...)
}

// UnmarshalJSON decodes data into dst using encoding/json/v2 with shared framework JSONOptions.
func UnmarshalJSON(data []byte, dst any, opts ...json.Options) error {
	if len(opts) == 0 {
		return json.Unmarshal(data, dst, jsonOpts)
	}
	return json.Unmarshal(data, dst, withJSONOpts(opts)...)
}

// UnmarshalJSONStrict decodes data into dst with shared JSONOptions while rejecting unknown JSON members.
func UnmarshalJSONStrict(data []byte, dst any) error {
	return json.Unmarshal(data, dst, jsonStrictOpts)
}

// UnmarshalJSONStrictPlain decodes data into dst while rejecting unknown JSON members,
// without custom duration unmarshalers. Use only when dst's static type graph cannot contain time.Duration.
func UnmarshalJSONStrictPlain(data []byte, dst any) error {
	return json.Unmarshal(data, dst, jsonStrictPlainOpts)
}

const hexDigits = "0123456789abcdef"

// AppendJSONString appends s as a JSON-encoded string literal (with surrounding quotes) to buf,
// matching encoding/json/v2 default escaping (RFC 8259, replacing invalid UTF-8 with \ufffd,
// without HTML-escaping <, >, or &).
func AppendJSONString(buf *bytes.Buffer, s string) {
	buf.WriteByte('"')
	start := 0
	for i := 0; i < len(s); {
		b := s[i]
		if b < utf8.RuneSelf {
			if b >= 0x20 && b != '"' && b != '\\' {
				i++
				continue
			}
			if start < i {
				buf.WriteString(s[start:i])
			}
			switch b {
			case '"':
				buf.WriteString(`\"`)
			case '\\':
				buf.WriteString(`\\`)
			case '\b':
				buf.WriteString(`\b`)
			case '\f':
				buf.WriteString(`\f`)
			case '\n':
				buf.WriteString(`\n`)
			case '\r':
				buf.WriteString(`\r`)
			case '\t':
				buf.WriteString(`\t`)
			default:
				var esc [6]byte
				esc[0] = '\\'
				esc[1] = 'u'
				esc[2] = '0'
				esc[3] = '0'
				esc[4] = hexDigits[b>>4]
				esc[5] = hexDigits[b&0xf]
				buf.Write(esc[:])
			}
			i++
			start = i
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && size == 1 {
			if start < i {
				buf.WriteString(s[start:i])
			}
			buf.WriteString("\ufffd")
			i++
			start = i
			continue
		}
		i += size
	}
	if start < len(s) {
		buf.WriteString(s[start:])
	}
	buf.WriteByte('"')
}

// parseDurationBytes parses a Go duration string directly from raw UTF-8 bytes
// without allocating. Returning ok=false tells the caller to fall back to
// time.ParseDuration so error messages and edge cases match stdlib identically.
func parseDurationBytes(b []byte) (time.Duration, bool) {
	var d uint64
	neg := false
	if len(b) > 0 && (b[0] == '-' || b[0] == '+') {
		neg = b[0] == '-'
		b = b[1:]
	}
	if len(b) == 1 && b[0] == '0' {
		return 0, true
	}
	if len(b) == 0 {
		return 0, false
	}
	for len(b) > 0 {
		var v, f uint64
		var scale float64 = 1

		if b[0] != '.' && (b[0] < '0' || b[0] > '9') {
			return 0, false
		}
		pl := len(b)
		var ok bool
		v, b, ok = leadingIntBytes(b)
		if !ok {
			return 0, false
		}
		pre := pl != len(b)

		post := false
		if len(b) > 0 && b[0] == '.' {
			b = b[1:]
			pl := len(b)
			f, scale, b = leadingFractionBytes(b)
			post = pl != len(b)
		}
		if !pre && !post {
			return 0, false
		}

		i := 0
		for ; i < len(b); i++ {
			c := b[i]
			if c == '.' || (c >= '0' && c <= '9') {
				break
			}
		}
		if i == 0 {
			return 0, false
		}
		unit, ok := durationUnitBytes(b[:i])
		if !ok {
			return 0, false
		}
		b = b[i:]
		if v > (1<<63)/unit {
			return 0, false
		}
		v *= unit
		if f > 0 {
			v += uint64(float64(f) * (float64(unit) / scale))
			if v > 1<<63 {
				return 0, false
			}
		}
		d += v
		if d > 1<<63 {
			return 0, false
		}
	}
	if neg {
		if d == 1<<63 {
			return math.MinInt64, true
		}
		return -time.Duration(d), true
	}
	if d > math.MaxInt64 {
		return 0, false
	}
	return time.Duration(d), true
}

func leadingIntBytes(b []byte) (uint64, []byte, bool) {
	var x uint64
	i := 0
	for ; i < len(b); i++ {
		c := b[i]
		if c < '0' || c > '9' {
			break
		}
		if x > (1<<63)/10 {
			return 0, nil, false
		}
		x = x*10 + uint64(c-'0')
		if x > 1<<63 {
			return 0, nil, false
		}
	}
	return x, b[i:], true
}

func leadingFractionBytes(b []byte) (uint64, float64, []byte) {
	var x uint64
	scale := 1.0
	overflow := false
	i := 0
	for ; i < len(b); i++ {
		c := b[i]
		if c < '0' || c > '9' {
			break
		}
		if overflow {
			continue
		}
		if x > (1<<63-1)/10 {
			overflow = true
			continue
		}
		y := x*10 + uint64(c-'0')
		if y > 1<<63 {
			overflow = true
			continue
		}
		x = y
		scale *= 10
	}
	return x, scale, b[i:]
}

func durationUnitBytes(u []byte) (uint64, bool) {
	switch len(u) {
	case 1:
		switch u[0] {
		case 's':
			return uint64(time.Second), true
		case 'm':
			return uint64(time.Minute), true
		case 'h':
			return uint64(time.Hour), true
		}
	case 2:
		if u[1] == 's' {
			switch u[0] {
			case 'n':
				return uint64(time.Nanosecond), true
			case 'u':
				return uint64(time.Microsecond), true
			case 'm':
				return uint64(time.Millisecond), true
			}
		}
	case 3:
		if u[2] == 's' && ((u[0] == 0xc2 && u[1] == 0xb5) || (u[0] == 0xce && u[1] == 0xbc)) {
			return uint64(time.Microsecond), true
		}
	}
	return 0, false
}
