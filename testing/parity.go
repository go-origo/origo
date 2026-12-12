package origotest

import (
	"bytes"
	"cmp"
	"context"
	"encoding"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-origo/origo/cli"
	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/channel"
)

// ParityOption configures a Parity check.
type ParityOption func(*parityConfig)

type parityInput struct {
	val   any
	apply func(context.Context) context.Context
}

type parityConfig struct {
	ctx    context.Context
	inputs []parityInput
}

// With supplies a typed middleware or resolver input struct (such as an auth
// token struct) to Parity so it is passed to Call via core.WithInput and
// encoded into each transport's headers, cookies, flags, or arguments.
func With[T any](v T) ParityOption {
	return func(pc *parityConfig) {
		pc.inputs = append(pc.inputs, parityInput{
			val:   v,
			apply: func(ctx context.Context) context.Context { return core.WithInput(ctx, v) },
		})
	}
}

// WithContext sets the context used by Parity.
func WithContext(ctx context.Context) ParityOption {
	return func(pc *parityConfig) {
		pc.ctx = ctx
	}
}

type outsideKey struct {
	ch, kind, name string
}

type inputIndex struct {
	normal  map[string]reflect.Value
	outside map[outsideKey]reflect.Value
}

type normalizedOutcome struct {
	isErr    bool
	category core.Category
	code     string
	message  string
	fields   []core.FieldError
	body     any
}

// Parity runs cmd with in through Call and every channel (HTTP, CLI, MCP) the
// command is bound to and enabled on c, failing t if any channel diverges from Call.
func Parity[I, O any](t testing.TB, c *Client, cmd *core.Command[I, O], in I, opts ...ParityOption) {
	t.Helper()
	if c == nil || cmd == nil {
		t.Fatal("origotest.Parity: client and command must not be nil")
	}

	pc := parityConfig{ctx: t.Context()}
	for _, opt := range opts {
		if opt != nil {
			opt(&pc)
		}
	}

	callCtx := pc.ctx
	for _, extra := range pc.inputs {
		callCtx = extra.apply(callCtx)
	}

	info := cmd.Info()
	callOut, callErr := cmd.Call(callCtx, in)
	want := normalizeCallOutcome(c, info, callOut, callErr)

	idx := indexInputs(t, in, pc.inputs)
	checked := 0

	if view, ok := info.For("http"); ok && c.httpHandler != nil && info.RawHTTPHandler(channel.Key{}) == nil {
		checked++
		res := runHTTPParity(pc.ctx, t, c, info, view, idx)
		compareOutcome(t, "http", want, normalizeResultOutcome(t, res))
	}
	if view, ok := info.For("cli"); ok && c.hasCLI {
		checked++
		res := runCLIParity(pc.ctx, t, c, info, view, idx)
		compareOutcome(t, "cli", want, normalizeResultOutcome(t, res))
	}
	if view, ok := info.For("mcp"); ok && c.mcpHandler != nil {
		checked++
		res := runMCPParity(pc.ctx, t, c, info, view, idx)
		compareOutcome(t, "mcp", want, normalizeResultOutcome(t, res))
	}
	if checked == 0 {
		t.Fatalf("origotest.Parity: command %s has no enabled HTTP, CLI, or MCP channel to check", info.String())
	}
}

func normalizeCallOutcome(c *Client, info *core.Info, out any, err error) normalizedOutcome {
	if err != nil {
		if ce, ok := errors.AsType[*core.Error](err); ok && ce != nil {
			return normalizedOutcome{
				isErr:    true,
				category: ce.Category,
				code:     ce.Code,
				message:  ce.Message,
				fields:   sortFields(ce.Fields),
			}
		}
		if f, ok := errors.AsType[core.Failure](err); ok && f != nil {
			ft := reflect.TypeOf(f)
			if view, ok := info.For(""); ok {
				for _, ve := range view.Errors {
					if ve.Data != nil && reflect.TypeOf(ve.Data) == ft {
						return normalizedOutcome{
							isErr:    true,
							category: ve.Category,
							code:     ve.Code,
							message:  err.Error(),
						}
					}
				}
			}
			if m, ok := c.errsByType[ft]; ok {
				return normalizedOutcome{
					isErr:    true,
					category: m.category,
					code:     m.code,
					message:  err.Error(),
				}
			}
		}
		return normalizedOutcome{
			isErr:    true,
			category: core.CategoryInternal,
			code:     core.Internal.Code,
			message:  core.Internal.Message,
		}
	}

	outInfo := info.Output()
	if outInfo.Result == nil {
		return normalizedOutcome{}
	}
	val, err := normalizeJSONValue(outInfo.Of(out))
	if err != nil {
		return normalizedOutcome{isErr: true, category: core.CategoryInternal, code: core.Internal.Code, message: err.Error()}
	}
	return normalizedOutcome{body: val}
}

func normalizeResultOutcome(t testing.TB, r *Result) normalizedOutcome {
	t.Helper()
	if r.Err != nil {
		return normalizedOutcome{
			isErr:    true,
			category: r.Err.Category,
			code:     r.Err.Code,
			message:  r.Err.Message,
			fields:   sortFields(r.Err.Fields),
		}
	}
	trimmed := bytes.TrimSpace(r.Body)
	if len(trimmed) == 0 {
		return normalizedOutcome{}
	}
	var val any
	if err := channel.UnmarshalJSON(trimmed, &val); err != nil {
		t.Fatalf("origotest.Parity: %s returned non-JSON body %q: %v", r.Channel, string(trimmed), err)
	}
	return normalizedOutcome{body: val}
}

func compareOutcome(t testing.TB, ch string, want, got normalizedOutcome) {
	t.Helper()
	if want.isErr != got.isErr {
		t.Errorf("parity %s vs Call: error mismatch: %s isErr=%v (%s/%s: %s), Call isErr=%v (%s/%s: %s)",
			ch, ch, got.isErr, got.category, got.code, got.message, want.isErr, want.category, want.code, want.message)
		return
	}
	if want.isErr {
		// MCP errors carry only plain text, so dynamic error messages may not resolve back to a code.
		if ch == "mcp" && got.code == "" && len(want.fields) == 0 {
			if got.message != want.message {
				t.Errorf("parity mcp vs Call: error message = %q, want %q", got.message, want.message)
			}
			return
		}
		if got.category != want.category {
			t.Errorf("parity %s vs Call: category = %q, want %q", ch, got.category, want.category)
		}
		if want.code != "" && got.code != "" && got.code != want.code {
			t.Errorf("parity %s vs Call: code = %q, want %q", ch, got.code, want.code)
		}
		if !slices.Equal(got.fields, want.fields) {
			t.Errorf("parity %s vs Call: fields = %+v, want %+v", ch, got.fields, want.fields)
		}
		return
	}
	if !reflect.DeepEqual(got.body, want.body) {
		gotJSON, _ := channel.MarshalJSON(got.body, json.Deterministic(true))
		wantJSON, _ := channel.MarshalJSON(want.body, json.Deterministic(true))
		t.Errorf("parity %s vs Call: body mismatch:\n  %s: %s\n  Call: %s", ch, ch, gotJSON, wantJSON)
	}
}

func sortFields(in []core.FieldError) []core.FieldError {
	if len(in) == 0 {
		return nil
	}
	out := slices.Clone(in)
	slices.SortFunc(out, func(a, b core.FieldError) int {
		if d := cmp.Compare(a.Field, b.Field); d != 0 {
			return d
		}
		return cmp.Compare(a.Message, b.Message)
	})
	return out
}

func indexInputs(t testing.TB, mainIn any, extras []parityInput) inputIndex {
	t.Helper()
	idx := inputIndex{
		normal:  make(map[string]reflect.Value),
		outside: make(map[outsideKey]reflect.Value),
	}
	if mainIn != nil {
		walkInputStruct(t, reflect.ValueOf(mainIn), &idx)
	}
	for _, ex := range extras {
		if ex.val != nil {
			walkInputStruct(t, reflect.ValueOf(ex.val), &idx)
		}
	}
	return idx
}

func walkInputStruct(t testing.TB, v reflect.Value, idx *inputIndex) {
	t.Helper()
	for v.Kind() == reflect.Pointer {
		if v.IsNil() {
			return
		}
		v = v.Elem()
	}
	if v.Kind() != reflect.Struct {
		return
	}
	rt := v.Type()
	for i := range rt.NumField() {
		sf := rt.Field(i)
		fv := v.Field(i)
		if _, isExt := sf.Tag.Lookup("ext"); isExt {
			continue
		}
		name, _, _ := strings.Cut(sf.Tag.Get("json"), ",")
		if sf.Anonymous && name == "" && !channel.Tagged(sf.Tag) {
			walkInputStruct(t, fv, idx)
			continue
		}
		if !sf.IsExported() {
			continue
		}
		if name != "" && name != "-" {
			if _, exists := idx.normal[name]; !exists {
				idx.normal[name] = fv
			}
		}
		for _, ch := range []string{"http", "cli", "mcp"} {
			if kind, keyName, ok := channel.Tag(sf.Tag, ch); ok && keyName != "" {
				k := outsideKey{ch: ch, kind: kind, name: keyName}
				if _, exists := idx.outside[k]; !exists {
					idx.outside[k] = fv
				}
			}
		}
	}
}

func runHTTPParity(ctx context.Context, t testing.TB, c *Client, info *core.Info, view core.View, idx inputIndex) *Result {
	t.Helper()
	method := info.Method("http")
	pathTemplate := info.Address("http")

	pathParams := make(map[string]bool)
	for seg := range strings.SplitSeq(pathTemplate, "/") {
		if name, _, ok := channel.PathParam(seg); ok {
			pathParams[name] = true
		}
	}

	pathValues := make(map[string]string)
	bodyObj := make(map[string]any)
	opts := []RequestOption{Context(ctx)}
	hasBody := false

	for _, f := range view.Fields {
		if !f.Normal("http") {
			continue
		}
		from, name, _ := channel.Tag(f.Tag, "http")
		if name == "" {
			name = f.Name
		}
		switch {
		case from == "" && pathParams[name]:
			from = "path"
		case from == "" && slices.Contains([]string{"GET", "DELETE", "HEAD", "OPTIONS"}, method):
			from = "query"
		case from == "":
			from = "body"
		}

		rv, ok := idx.normal[f.Name]
		switch from {
		case "path":
			if !ok {
				t.Fatalf("origotest.Parity: HTTP path parameter %q (field %q) has no input value", name, f.Name)
			}
			vals, err := formatTextValues(rv)
			if err != nil || len(vals) != 1 || vals[0] == "" {
				t.Fatalf("origotest.Parity: cannot encode HTTP path parameter %q: %v", name, err)
			}
			pathValues[name] = vals[0]
		case "query":
			if !ok || isOmittedZero(rv) {
				continue
			}
			vals, err := formatTextValues(rv)
			if err != nil {
				t.Fatalf("origotest.Parity: cannot encode HTTP query parameter %q: %v", name, err)
			}
			for _, v := range vals {
				opts = append(opts, Query(name, v))
			}
		case "body":
			hasBody = true
			if !ok || isOmittedZero(rv) {
				continue
			}
			b, err := presenceJSON(rv)
			if err != nil {
				t.Fatalf("origotest.Parity: cannot JSON-encode HTTP body field %q: %v", f.Name, err)
			}
			bodyObj[f.Name] = b
		default:
			t.Fatalf("origotest.Parity: unsupported HTTP source %q for field %q", from, f.Name)
		}
	}

	for _, o := range view.Outside {
		if o.Channel != "http" {
			continue
		}
		rv, ok := idx.outside[outsideKey{ch: "http", kind: o.Kind, name: o.Name}]
		if !ok || isOmittedZero(rv) {
			continue
		}
		vals, err := formatTextValues(rv)
		if err != nil {
			t.Fatalf("origotest.Parity: cannot encode HTTP %s %q: %v", o.Kind, o.Name, err)
		}
		for _, v := range vals {
			switch o.Kind {
			case "header":
				opts = append(opts, Header(o.Name, v))
			case "cookie":
				opts = append(opts, Cookie(&http.Cookie{Name: o.Name, Value: v})) //nolint:gosec // synthetic test request cookie
			default:
				t.Fatalf("origotest.Parity: unsupported HTTP outside kind %q for %q", o.Kind, o.Name)
			}
		}
	}

	var segs []string
	for seg := range strings.SplitSeq(pathTemplate, "/") {
		if name, _, ok := channel.PathParam(seg); ok {
			val, present := pathValues[name]
			if !present {
				t.Fatalf("origotest.Parity: missing value for HTTP path segment %q", seg)
			}
			segs = append(segs, url.PathEscape(val))
			continue
		}
		segs = append(segs, seg)
	}
	if hasBody {
		opts = append(opts, JSON(bodyObj))
	}
	return c.HTTP(method+" "+strings.Join(segs, "/"), opts...)
}

func runCLIParity(ctx context.Context, t testing.TB, c *Client, info *core.Info, view core.View, idx inputIndex) *Result {
	t.Helper()
	args := strings.Fields(info.Address("cli"))
	for _, f := range view.Fields {
		if !f.Normal("cli") {
			continue
		}
		rv, ok := idx.normal[f.Name]
		if !ok || isOmittedZero(rv) {
			continue
		}
		args = appendCLIFlag(t, args, f.Name, rv, f.Textual())
	}
	for _, o := range view.Outside {
		if o.Channel != "cli" {
			continue
		}
		rv, ok := idx.outside[outsideKey{ch: "cli", kind: o.Kind, name: o.Name}]
		if !ok || isOmittedZero(rv) {
			continue
		}
		args = appendCLIFlag(t, args, o.Name, rv, o.Field.Textual())
	}
	if hasCLIConfirm(info) {
		args = append(args, "--yes")
	}
	return c.CLIContext(ctx, args...)
}

type cliConfirmer interface {
	CLIConfirm(context.Context) string
}

var cliConfirmerT = reflect.TypeFor[cliConfirmer]()

func hasCLIConfirm(info *core.Info) bool {
	if v, ok := info.Value(cli.Confirm); ok {
		if s, ok := v.(string); ok && s != "" {
			return true
		}
	}
	return info.In != nil && (info.In.Implements(cliConfirmerT) || reflect.PointerTo(info.In).Implements(cliConfirmerT))
}

func appendCLIFlag(t testing.TB, args []string, name string, rv reflect.Value, textual bool) []string {
	t.Helper()
	if textual {
		vals, err := formatTextValues(rv)
		if err != nil {
			t.Fatalf("origotest.Parity: cannot encode CLI flag --%s: %v", name, err)
		}
		for _, v := range vals {
			args = append(args, "--"+name+"="+v)
		}
		return args
	}
	b, err := presenceJSON(rv)
	if err != nil {
		t.Fatalf("origotest.Parity: cannot JSON-encode CLI flag --%s: %v", name, err)
	}
	return append(args, "--"+name+"="+string(b))
}

func runMCPParity(ctx context.Context, t testing.TB, c *Client, info *core.Info, view core.View, idx inputIndex) *Result {
	t.Helper()
	tool := info.Address("mcp")
	argsMap := make(map[string]any)
	opts := []RequestOption{Context(ctx)}

	for _, f := range view.Fields {
		if !f.Normal("mcp") {
			continue
		}
		rv, ok := idx.normal[f.Name]
		if !ok || isOmittedZero(rv) {
			continue
		}
		b, err := presenceJSON(rv)
		if err != nil {
			t.Fatalf("origotest.Parity: cannot JSON-encode MCP argument %q: %v", f.Name, err)
		}
		argsMap[f.Name] = b
	}
	for _, o := range view.Outside {
		if o.Channel != "mcp" {
			continue
		}
		rv, ok := idx.outside[outsideKey{ch: "mcp", kind: o.Kind, name: o.Name}]
		if !ok || isOmittedZero(rv) {
			continue
		}
		vals, err := formatTextValues(rv)
		if err != nil {
			t.Fatalf("origotest.Parity: cannot encode MCP %s %q: %v", o.Kind, o.Name, err)
		}
		for _, v := range vals {
			if o.Kind != "header" {
				t.Fatalf("origotest.Parity: unsupported MCP outside kind %q for %q", o.Kind, o.Name)
			}
			opts = append(opts, Header(o.Name, v))
		}
	}
	return c.MCP(tool, argsMap, opts...)
}

func isOmittedZero(v reflect.Value) bool {
	if !v.IsValid() {
		return true
	}
	// A non-nil pointer explicitly carries a value even if its element is zero.
	if v.Kind() == reflect.Pointer {
		return v.IsNil()
	}
	return v.IsZero()
}

var (
	textMarshalerT = reflect.TypeFor[encoding.TextMarshaler]()
	durationT      = reflect.TypeFor[time.Duration]()
	timeT          = reflect.TypeFor[time.Time]()
)

func formatTextValues(v reflect.Value) ([]string, error) {
	if !v.IsValid() {
		return nil, nil
	}
	for v.Kind() == reflect.Pointer {
		if v.IsNil() {
			return nil, nil
		}
		v = v.Elem()
	}
	if value, present, ok := sometimesValue(v); ok {
		if !present {
			return nil, nil
		}
		return formatTextValues(value)
	}
	if v.Type() == durationT {
		return []string{v.Interface().(time.Duration).String()}, nil
	}
	if v.Type() == timeT {
		return []string{v.Interface().(time.Time).Format(time.RFC3339Nano)}, nil
	}
	if m, ok := asTextMarshaler(v); ok {
		b, err := m.MarshalText()
		if err != nil {
			return nil, err
		}
		return []string{string(b)}, nil
	}
	if v.Kind() == reflect.Slice && v.Type().Elem().Kind() != reflect.Uint8 {
		out := make([]string, 0, v.Len())
		for i := range v.Len() {
			elem, err := formatTextValues(v.Index(i))
			if err != nil {
				return nil, err
			}
			out = append(out, elem...)
		}
		return out, nil
	}
	switch v.Kind() {
	case reflect.String:
		return []string{v.String()}, nil
	case reflect.Bool:
		return []string{strconv.FormatBool(v.Bool())}, nil
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return []string{strconv.FormatInt(v.Int(), 10)}, nil
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		return []string{strconv.FormatUint(v.Uint(), 10)}, nil
	case reflect.Float32:
		return []string{strconv.FormatFloat(v.Float(), 'f', -1, 32)}, nil
	case reflect.Float64:
		return []string{strconv.FormatFloat(v.Float(), 'f', -1, 64)}, nil
	default:
		return nil, fmt.Errorf("type %v cannot be encoded as text", v.Type())
	}
}

// sometimesValue unwraps a core.Sometimes into its Value and whether it is present.
func sometimesValue(v reflect.Value) (value reflect.Value, present, ok bool) {
	if _, ok := core.SometimesElem(v.Type()); !ok {
		return reflect.Value{}, false, false
	}
	return v.FieldByName("Value"), v.FieldByName("Present").Bool(), true
}

// presenceJSON encodes v for a JSON body or argument. Zero struct fields are left
// out, so an absent core.Sometimes nested in a struct stays absent instead of
// arriving as null (which counts as sent). For every other field, leaving out a
// zero value decodes to the same zero value.
func presenceJSON(v reflect.Value) (jsontext.Value, error) {
	b, err := channel.MarshalJSON(v.Interface(), json.OmitZeroStructFields(true))
	return jsontext.Value(b), err
}

func asTextMarshaler(v reflect.Value) (encoding.TextMarshaler, bool) {
	if v.Type().Implements(textMarshalerT) {
		return v.Interface().(encoding.TextMarshaler), true
	}
	if reflect.PointerTo(v.Type()).Implements(textMarshalerT) {
		ptr := reflect.New(v.Type())
		ptr.Elem().Set(v)
		return ptr.Interface().(encoding.TextMarshaler), true
	}
	return nil, false
}
