// Package channel defines internal transport contracts shared between core origo
// and its first-party channel packages (web, cli, mcp).
//
// Because it lives under internal/, external packages cannot import it or
// construct a channel.Key, keeping the Channel interface sealed to origo.
package channel

import (
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// Key is an unforgeable capability token required by methods that only
// first-party origo channels may implement or invoke.
type Key struct{}

// ResponseHeader records a single response header mutation from core.SetResponseHeader or AddResponseHeader.
type ResponseHeader struct {
	Name, Value string
	Add         bool
}

// ResponseHeaderSink records response headers without allocating a per-request closure.
type ResponseHeaderSink interface {
	WriteResponseHeader(name, value string, add bool)
}

// Raw carries a single input field value as received by a channel:
// either raw JSON bytes (JSON body / MCP arguments / CLI non-textual flag),
// one or more plain text strings (query, path, header, cookie, CLI args),
// a single unboxed text string (when HasSingle is true),
// or a value already decoded into the declared Go field type.
type Raw struct {
	JSON      []byte
	Text      []string
	Value     reflect.Value
	Single    string
	HasSingle bool
}

// Request supplies input values and transport hooks for a single command invocation from a channel.
type Request struct {
	// OnRawError observes errors before translation and replaces core error logging.
	OnRawError func(error)
	// Read retrieves a normal input field by its canonical json name.
	Read func(field string) (Raw, bool, error)
	// ReadBody lazily returns raw JSON object bytes when all inputs come from the JSON body.
	ReadBody func() ([]byte, error)
	// CheckEmpty checks unused input after middleware and resolvers have run.
	CheckEmpty func() error
	// Outside retrieves values bound exclusively from transport-specific
	// sources ("header", "cookie", or "flag").
	Outside func(kind, name string) ([]string, bool)
	// ResponseHeader sets or appends a response header when supported by the channel.
	ResponseHeader func(name, value string, add bool)
	// ResponseHeaderSink is an optional allocation-free sink preferred over ResponseHeader when non-nil.
	ResponseHeaderSink ResponseHeaderSink
	// Confirm prompts the user for interactive confirmation before executing the command.
	Confirm func(prompt string) error
}

// HTTPMounter is optionally implemented by channels (such as mcp) that can
// mount an http.Handler directly onto the web server's mux.
type HTTPMounter interface {
	MountHTTP(Key) (path string, handler http.Handler)
}

// HTTPDrainer is optionally implemented by HTTPMounter channels whose connections outlive
// net/http's Server.Shutdown, such as hijacked WebSocket connections. The web channel calls
// DrainHTTP once when shutdown begins: the channel stops taking new work, lets running work
// finish, then returns from its handlers. Request contexts are canceled only when the web
// ShutdownTimeout expires.
type HTTPDrainer interface {
	DrainHTTP(Key)
}

// HTTPReceiver is implemented by the web channel to mount HTTPMounter
// channels in a second phase after every channel's Attach has completed.
type HTTPReceiver interface {
	Mount(Key, []HTTPMounter) error
}

// Use classifies where a struct tag appears so channel tags can be validated
// even for channels that are not currently attached to the App.
type Use int

const (
	// Input marks fields inside command, middleware, or resolver input structs.
	Input Use = 1 << iota
	// Output marks fields inside command output structs.
	Output
	// Error marks payload/header fields inside Failure error structs.
	Error
	// ErrorStatus marks the embedded origo category field inside Failure error structs.
	ErrorStatus
)

var kinds = map[string]map[string]Use{
	"http": {
		"path":   Input,
		"query":  Input,
		"body":   Input,
		"cookie": Input,
		"header": Input | Output | Error,
		"status": Output | ErrorStatus,
	},
	"cli":  {"flag": Input},
	"mcp":  {"header": Input},
	"cron": {},
	"ws":   {"header": Input, "cookie": Input},
	"grpc": {"field": Input | Output, "header": Input},
}

// Names lists every built-in channel name.
var Names = []string{"http", "cli", "mcp", "cron", "ws", "grpc"}

// Tag parses a channel tag such as `http:"header=Location"` into its kind and
// optional target name.
func Tag(t reflect.StructTag, ch string) (kind, value string, ok bool) {
	v, ok := t.Lookup(ch)
	kind, value, _ = strings.Cut(v, "=")
	return kind, value, ok
}

// Tagged reports whether t carries a tag for any known channel.
func Tagged(t reflect.StructTag) bool {
	return slices.ContainsFunc(Names, func(ch string) bool {
		_, ok := t.Lookup(ch)
		return ok
	})
}

// IsOutside reports whether any channel reads the field exclusively from an
// external transport mechanism (header, cookie, or flag).
func IsOutside(t reflect.StructTag) bool {
	return slices.ContainsFunc(Names, func(ch string) bool {
		kind, _, _ := Tag(t, ch)
		return kind == "header" || kind == "cookie" || kind == "flag"
	})
}

// GRPCBinaryHeader reports whether a field binds raw binary gRPC metadata.
func GRPCBinaryHeader(tag reflect.StructTag) bool {
	kind, name, _ := Tag(tag, "grpc")
	return kind == "header" && strings.HasSuffix(strings.ToLower(name), "-bin")
}

func isASCIILetter(b byte) bool {
	return (b >= 'A' && b <= 'Z') || (b >= 'a' && b <= 'z')
}

func isNameChar(b byte) bool {
	return isASCIILetter(b) || (b >= '0' && b <= '9') || b == '_' || b == '-'
}

func isValidName(s string) bool {
	if s == "" {
		return false
	}
	for i := range len(s) {
		if !isNameChar(s[i]) {
			return false
		}
	}
	return true
}

func isValidGRPCHeader(s string) bool {
	if s == "" {
		return false
	}
	for i := range len(s) {
		if b := s[i]; !isNameChar(b) && b != '.' {
			return false
		}
	}
	return true
}

func isValidFlag(s string) bool {
	if s == "" || !isASCIILetter(s[0]) {
		return false
	}
	for i := 1; i < len(s); i++ {
		if !isNameChar(s[i]) {
			return false
		}
	}
	return true
}

// Check validates channel tags on a struct field against the permitted usage
// context, regardless of which channels are configured on the App.
func Check(t reflect.StructTag, use Use) error {
	for _, kind := range []string{"path", "query", "header", "cookie", "status", "body", "flag"} {
		if v, ok := t.Lookup(kind); ok {
			return fmt.Errorf("%s:%q has no channel: write it as http:\"%s=...\", or cli:\"flag=...\"", kind, v, kind)
		}
	}
	for _, ch := range Names {
		tag, ok := t.Lookup(ch)
		if !ok {
			continue
		}
		kind, value, hasEq := strings.Cut(tag, "=")
		allowed, known := kinds[ch][kind]
		switch {
		case !known:
			return fmt.Errorf("%s:%q: %s has no %q", ch, tag, ch, kind)
		case allowed&use == 0:
			return fmt.Errorf("%s:%q can't be here", ch, tag)
		case kind == "status":
			var seen [8]int
			seenCount := 0
			for s := range strings.SplitSeq(value, ",") {
				n, err := strconv.Atoi(s)
				if err != nil || n < 200 || n > 599 || (use == ErrorStatus) != (n >= 400) || (use == ErrorStatus && s != value) {
					return fmt.Errorf("%s:%q: wrong status %q", ch, tag, s)
				}
				if slices.Contains(seen[:seenCount], n) {
					return fmt.Errorf("%s:%q: duplicate status %d", ch, tag, n)
				}
				if seenCount < len(seen) {
					seen[seenCount] = n
					seenCount++
				}
			}
		case kind == "body" && hasEq:
			return fmt.Errorf("%s:%q: body has no name: use the json tag", ch, tag)
		case hasEq && value == "":
			return fmt.Errorf("%s:%q needs a non-empty name after '='", ch, tag)
		case kind == "field":
			// Protobuf field numbers: 1..2^29-1, excluding the 19000-19999 range reserved by protobuf.
			n, err := strconv.Atoi(value)
			if err != nil || n < 1 || n > 1<<29-1 || (n >= 19000 && n <= 19999) {
				return fmt.Errorf("%s:%q needs a protobuf field number (1 to 536870911, not 19000-19999)", ch, tag)
			}
		case ch == "grpc" && kind == "header":
			if !isValidGRPCHeader(value) {
				return fmt.Errorf("%s:%q needs a valid gRPC metadata name", ch, tag)
			}
		case kind == "flag" && !isValidFlag(value):
			return fmt.Errorf("%s:%q needs a valid flag name starting with a letter", ch, tag)
		case value == "" && (kind == "header" || kind == "cookie"),
			value != "" && kind != "flag" && !isValidName(value):
			return fmt.Errorf("%s:%q needs a valid name", ch, tag)
		}
	}
	return nil
}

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

// PathParam parses a single HTTP route segment like `{id}` or `{rest...}` into
// its parameter name and catch-all flag. It supports Unicode letters and digits
// after the leading letter or underscore, matching Go identifier rules.
func PathParam(segment string) (name string, wildcard bool, ok bool) {
	if !strings.HasPrefix(segment, "{") || !strings.HasSuffix(segment, "}") {
		return "", false, false
	}
	raw := segment[1 : len(segment)-1]
	name, wildcard = strings.CutSuffix(raw, "...")
	if name == "" {
		return "", false, false
	}
	for i, r := range name {
		if r != '_' && !unicode.IsLetter(r) && (i == 0 || !unicode.IsDigit(r)) {
			return "", false, false
		}
	}
	return name, wildcard, true
}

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
