// Package origotest provides a cross-channel test client and parity assertions
// for origo applications. Import it as "github.com/go-origo/origo/testing"; its
// package name is origotest so test files can import Go's standard "testing"
// package alongside it without an alias.
package origotest

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/cli"
	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/channel"
	"github.com/go-origo/origo/mcp"
	"github.com/go-origo/origo/web"
)

// App is what New needs from *S for any S embedding core.Core[S].
type App interface {
	Build() error
	Exec(ctx context.Context, args ...string) error
	Commands() []*core.Info
	Channel(channel.Key, string) (core.Channel, error)
	CloseApp(channel.Key, context.Context) error
}

// Option adjusts origo.Config before New builds the test application.
type Option func(*origo.Config)

// WithConfig applies fn to a copy of the application's origo.Config before Build.
func WithConfig(fn func(*origo.Config)) Option {
	return func(cfg *origo.Config) {
		if fn != nil {
			fn(cfg)
		}
	}
}

// WithHTTP enables or overrides the HTTP channel configuration for the test client.
func WithHTTP(cfg web.Config) Option {
	return func(c *origo.Config) {
		replaceChannel(c, web.New(cfg))
	}
}

// WithCLI enables or overrides the CLI channel configuration for the test client.
// Out and Err are still redirected to in-memory buffers so Client.CLI captures them.
func WithCLI(cfg cli.Config) Option {
	return func(c *origo.Config) {
		replaceChannel(c, cli.New(cfg))
	}
}

// WithMCP enables or overrides the MCP channel configuration for the test client.
func WithMCP(cfg mcp.Config) Option {
	return func(c *origo.Config) {
		replaceChannel(c, mcp.New(cfg))
	}
}

// replaceChannel puts ch in the place of the channel of its type, or adds it.
func replaceChannel[T core.Channel](c *origo.Config, ch T) {
	if i := channelIndex[T](c.Channels); i >= 0 {
		c.Channels[i] = ch
		return
	}
	c.Channels = append(c.Channels, ch)
}

func channelIndex[T core.Channel](chs []core.Channel) int {
	return slices.IndexFunc(chs, func(ch core.Channel) bool {
		_, ok := ch.(T)
		return ok
	})
}

// RequestOption customizes an HTTP or MCP request sent through Client.
type RequestOption func(*requestConfig)

type requestConfig struct {
	ctx         context.Context
	body        []byte
	contentType string
	headers     http.Header
	cookies     []*http.Cookie
	query       url.Values
	marshalErr  error
}

// JSON marshals v using origo's JSON codec (so time.Duration formats consistently)
// and sets Content-Type to application/json.
func JSON(v any) RequestOption {
	return func(rc *requestConfig) {
		b, err := channel.MarshalJSON(v)
		if err != nil {
			rc.marshalErr = err
			return
		}
		rc.body = b
		if rc.contentType == "" {
			rc.contentType = "application/json"
		}
	}
}

// Body sets raw request body bytes for HTTP requests.
func Body(raw []byte) RequestOption {
	return func(rc *requestConfig) {
		rc.body = slices.Clone(raw)
	}
}

// ContentType sets the HTTP Content-Type header.
func ContentType(ct string) RequestOption {
	return func(rc *requestConfig) {
		rc.contentType = ct
	}
}

// Header adds a request header on HTTP or MCP calls.
func Header(key, value string) RequestOption {
	return func(rc *requestConfig) {
		if rc.headers == nil {
			rc.headers = make(http.Header)
		}
		rc.headers.Add(key, value)
	}
}

// Cookie adds an HTTP cookie to the request.
func Cookie(c *http.Cookie) RequestOption {
	return func(rc *requestConfig) {
		if c != nil {
			rc.cookies = append(rc.cookies, c)
		}
	}
}

// Query adds a URL query parameter to an HTTP request.
func Query(key, value string) RequestOption {
	return func(rc *requestConfig) {
		if rc.query == nil {
			rc.query = make(url.Values)
		}
		rc.query.Add(key, value)
	}
}

// Context sets the request context for HTTP, CLI, or MCP calls.
func Context(ctx context.Context) RequestOption {
	return func(rc *requestConfig) {
		rc.ctx = ctx
	}
}

type errMeta struct {
	category core.Category
	code     string
	message  string
	typ      reflect.Type
}

// Client invokes commands of a built origo application over HTTP, CLI, and MCP.
type Client struct {
	t           testing.TB
	app         App
	httpHandler http.Handler
	mcpHandler  http.Handler
	hasCLI      bool
	cliMu       sync.Mutex
	cliOut      *bytes.Buffer
	cliErr      *bytes.Buffer

	mcpMu      sync.Mutex
	mcpSession string
	mcpReady   bool

	errsByCode map[string]errMeta
	errsByType map[reflect.Type]errMeta
	mcpErrors  map[string][]errMeta // tool name -> declared errors
}

// New builds the application described by o with test channel adapters and fails t
// if Build returns an error.
func New[S any, P interface {
	*S
	App
}](t testing.TB, o origo.Options[S], opts ...Option) *Client {
	t.Helper()

	cfg := o.Config
	cfg.Channels = slices.Clone(cfg.Channels)
	appClock := cfg.Clock
	cfg.Clock = nil
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	if clock := cfg.Clock; clock == nil {
		cfg.Clock = appClock
	} else if configure := o.Configure; configure != nil {
		// Configure runs after the options: a clock it sets would silently unfreeze
		// the test's.
		o.Configure = func(cfg *origo.Config, env *origo.Env) {
			configure(cfg, env)
			cfg.Clock = clock
		}
	}

	var cliOut, cliErr *bytes.Buffer
	cliIndex := channelIndex[*cli.CommandLine](cfg.Channels)
	if cliIndex >= 0 {
		cliOut = &bytes.Buffer{}
		cliErr = &bytes.Buffer{}
		c := cfg.Channels[cliIndex].(*cli.CommandLine).Config(channel.Key{})
		c.Out, c.Err = cliOut, cliErr
		if c.In == nil {
			c.In = strings.NewReader("")
		}
		cfg.Channels[cliIndex] = cli.New(c)
	}
	o.Config = cfg
	o.Configure = recordReports(o.Configure)

	app, err := origo.New[S, P](o)
	if err != nil {
		t.Fatalf("origotest.New: %v", err)
	}
	t.Cleanup(func() {
		if err := P(app).CloseApp(channel.Key{}, context.Background()); err != nil {
			t.Errorf("origotest: Close: %v", err)
		}
	})

	c := &Client{
		t:          t,
		app:        P(app),
		hasCLI:     cliIndex >= 0,
		cliOut:     cliOut,
		cliErr:     cliErr,
		errsByCode: make(map[string]errMeta),
		errsByType: make(map[reflect.Type]errMeta),
		mcpErrors:  make(map[string][]errMeta),
	}

	if channelIndex[*web.Server](cfg.Channels) >= 0 {
		h, err := web.Handler(P(app))
		if err != nil {
			t.Fatalf("origotest.New: web.Handler: %v", err)
		}
		c.httpHandler = h
	}
	if channelIndex[*mcp.Server](cfg.Channels) >= 0 {
		h, err := mcp.Handler(P(app))
		if err != nil {
			t.Fatalf("origotest.New: mcp.Handler: %v", err)
		}
		c.mcpHandler = h
	}

	c.indexErrors()
	return c
}

func (c *Client) indexErrors() {
	for _, info := range c.app.Commands() {
		for ch, view := range info.Views() {
			for _, e := range view.Errors {
				m := errMeta{category: e.Category, code: e.Code, message: e.Message}
				if e.Data != nil {
					m.typ = reflect.TypeOf(e.Data)
					c.errsByType[m.typ] = m
				}
				if _, exists := c.errsByCode[e.Code]; !exists {
					c.errsByCode[e.Code] = m
				}
				if ch == "mcp" {
					if tool := info.Address("mcp"); tool != "" {
						c.mcpErrors[tool] = append(c.mcpErrors[tool], m)
					}
				}
			}
		}
	}
}

// HTTP invokes an HTTP route ("METHOD /path") through web.Handler without opening a
// port. The path may be a whole URL of the app, such as one of drive.TemporaryURL.
func (c *Client) HTTP(target string, opts ...RequestOption) *Result {
	c.t.Helper()
	if c.httpHandler == nil {
		c.t.Fatal("origotest: Channels does not list the HTTP channel")
	}
	method, path, ok := strings.Cut(strings.TrimSpace(target), " ")
	path = strings.TrimSpace(path)
	if !ok || method == "" || path == "" {
		c.t.Fatalf("origotest.HTTP: target %q must look like \"POST /v1/todos\"", target)
	}

	rc := requestConfig{ctx: c.t.Context()}
	for _, opt := range opts {
		if opt != nil {
			opt(&rc)
		}
	}
	if rc.marshalErr != nil {
		c.t.Fatalf("origotest.HTTP: %v", rc.marshalErr)
	}

	rawURL := path
	switch {
	case strings.HasPrefix(path, "http://"), strings.HasPrefix(path, "https://"):
	case strings.HasPrefix(path, "/"):
		rawURL = "http://localhost" + path
	default:
		rawURL = "http://localhost/" + path
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		c.t.Fatalf("origotest.HTTP: invalid path %q: %v", path, err)
	}
	if len(rc.query) > 0 {
		q := u.Query()
		for k, vals := range rc.query {
			for _, v := range vals {
				q.Add(k, v)
			}
		}
		u.RawQuery = q.Encode()
	}

	var bodyReader *bytes.Reader
	if len(rc.body) > 0 {
		bodyReader = bytes.NewReader(rc.body)
	} else {
		bodyReader = bytes.NewReader(nil)
	}
	reports := &reports{}
	rc.ctx = reports.in(rc.ctx)
	req := httptest.NewRequestWithContext(rc.ctx, method, u.String(), bodyReader)
	if rc.contentType != "" {
		req.Header.Set("Content-Type", rc.contentType)
	}
	for k, vals := range rc.headers {
		for _, v := range vals {
			req.Header.Add(k, v)
		}
	}
	for _, ck := range rc.cookies {
		req.AddCookie(ck)
	}

	rec := httptest.NewRecorder()
	c.httpHandler.ServeHTTP(rec, req)

	body := slices.Clone(rec.Body.Bytes())
	res := &Result{
		Channel:    "http",
		StatusCode: rec.Code,
		Headers:    rec.Header().Clone(),
		Body:       body,
		t:          c.t,
		client:     c,
		reports:    reports,
	}
	if rec.Code >= 400 {
		res.Err = c.decodeHTTPProblem(rec.Code, rec.Header().Get("Content-Type"), body)
	}
	return res
}

func (c *Client) decodeHTTPProblem(status int, contentType string, body []byte) *core.Error {
	var p struct {
		Title  string            `json:"title"`
		Status int               `json:"status"`
		Code   string            `json:"code"`
		Detail string            `json:"detail"`
		Errors []core.FieldError `json:"errors"`
	}
	if strings.HasPrefix(contentType, "application/problem+json") && len(bytes.TrimSpace(body)) > 0 {
		if err := channel.UnmarshalJSON(body, &p); err == nil {
			cat := categoryForHTTPStatus(status)
			if meta, ok := c.errsByCode[p.Code]; ok {
				cat = meta.category
			}
			return &core.Error{
				Category: cat,
				Code:     p.Code,
				Message:  p.Detail,
				Fields:   p.Errors,
			}
		}
	}
	return &core.Error{
		Category: categoryForHTTPStatus(status),
		Message:  strings.TrimSpace(string(body)),
	}
}

func categoryForHTTPStatus(status int) core.Category {
	switch status {
	case http.StatusBadRequest, http.StatusRequestEntityTooLarge, http.StatusUnsupportedMediaType, http.StatusMethodNotAllowed:
		return core.CategoryInvalid
	case http.StatusUnauthorized:
		return core.CategoryUnauthenticated
	case http.StatusForbidden:
		return core.CategoryForbidden
	case http.StatusNotFound:
		return core.CategoryNotFound
	case http.StatusConflict:
		return core.CategoryConflict
	case http.StatusTooManyRequests:
		return core.CategoryLimited
	case http.StatusServiceUnavailable:
		return core.CategoryUnavailable
	case http.StatusGatewayTimeout:
		return core.CategoryTimeout
	default:
		return core.CategoryInternal
	}
}

// CLI runs a CLI command through App.Exec and captures stdout, stderr, exit code,
// and any public error.
func (c *Client) CLI(args ...string) *Result {
	c.t.Helper()
	return c.CLIContext(c.t.Context(), args...)
}

// CLIContext runs a CLI command with an explicit context.
func (c *Client) CLIContext(ctx context.Context, args ...string) *Result {
	c.t.Helper()
	if !c.hasCLI {
		c.t.Fatal("origotest: Channels does not list the CLI channel")
	}
	c.cliMu.Lock()
	defer c.cliMu.Unlock()

	c.cliOut.Reset()
	c.cliErr.Reset()
	reports := &reports{}
	err := c.app.Exec(reports.in(ctx), args...)
	out := slices.Clone(c.cliOut.Bytes())
	errOut := slices.Clone(c.cliErr.Bytes())

	res := &Result{
		Channel:    "cli",
		StatusCode: core.ExitCode(err),
		Body:       out,
		Stderr:     errOut,
		t:          c.t,
		client:     c,
		reports:    reports,
	}
	if err != nil {
		if ce, ok := errors.AsType[*core.Error](err); ok && ce != nil {
			res.Err = ce
		} else {
			res.Err = &core.Error{
				Category: core.CategoryInternal,
				Code:     "internal",
				Message:  err.Error(),
			}
		}
	}
	return res
}

// MCP invokes an MCP tool over Streamable HTTP (mcp.Handler). The initialize
// handshake and Mcp-Session-Id header are handled automatically.
func (c *Client) MCP(tool string, args any, opts ...RequestOption) *Result {
	c.t.Helper()
	if c.mcpHandler == nil {
		c.t.Fatal("origotest: Channels does not list the MCP channel")
	}

	rc := requestConfig{ctx: c.t.Context()}
	for _, opt := range opts {
		if opt != nil {
			opt(&rc)
		}
	}
	if rc.marshalErr != nil {
		c.t.Fatalf("origotest.MCP: %v", rc.marshalErr)
	}

	sessionID := c.ensureMCPSession(rc.ctx)

	var rawArgs jsontext.Value
	if args == nil {
		rawArgs = jsontext.Value(`{}`)
	} else {
		b, err := channel.MarshalJSON(args)
		if err != nil {
			c.t.Fatalf("origotest.MCP: marshal arguments: %v", err)
		}
		rawArgs = jsontext.Value(b)
	}

	payload, err := channel.MarshalJSON(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      tool,
			"arguments": rawArgs,
		},
	})
	if err != nil {
		c.t.Fatalf("origotest.MCP: marshal request: %v", err)
	}

	reports := &reports{}
	rc.ctx = reports.in(rc.ctx)
	req := httptest.NewRequestWithContext(rc.ctx, http.MethodPost, "http://localhost/", bytes.NewReader(payload))
	req.Header.Set("Content-Type", "application/json")
	if sessionID != "" {
		req.Header.Set("Mcp-Session-Id", sessionID)
	}
	for k, vals := range rc.headers {
		for _, v := range vals {
			req.Header.Add(k, v)
		}
	}

	rec := httptest.NewRecorder()
	c.mcpHandler.ServeHTTP(rec, req)

	res := c.decodeMCPResult(tool, rec.Code, rec.Body.Bytes())
	res.reports = reports
	return res
}

func (c *Client) ensureMCPSession(ctx context.Context) string {
	c.t.Helper()
	c.mcpMu.Lock()
	defer c.mcpMu.Unlock()
	if c.mcpReady {
		return c.mcpSession
	}
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, "http://localhost/",
		strings.NewReader(`{"jsonrpc":"2.0","id":0,"method":"initialize","params":{}}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	c.mcpHandler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		c.t.Fatalf("origotest.MCP: initialize failed (%d): %s", rec.Code, rec.Body.String())
	}
	c.mcpSession = rec.Header().Get("Mcp-Session-Id")
	c.mcpReady = true
	return c.mcpSession
}

func (c *Client) decodeMCPResult(tool string, httpStatus int, body []byte) *Result {
	res := &Result{
		Channel: "mcp",
		t:       c.t,
		client:  c,
	}
	if httpStatus != http.StatusOK {
		res.StatusCode = 1
		res.Body = slices.Clone(body)
		res.Err = &core.Error{
			Category: categoryForHTTPStatus(httpStatus),
			Message:  strings.TrimSpace(string(body)),
		}
		return res
	}

	var rpc struct {
		Result *struct {
			IsError           bool           `json:"isError"`
			StructuredContent jsontext.Value `json:"structuredContent"`
			Content           []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		} `json:"result"`
		Error *struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := channel.UnmarshalJSON(body, &rpc); err != nil {
		res.StatusCode = 1
		res.Body = slices.Clone(body)
		res.Err = &core.Error{
			Category: core.CategoryInternal,
			Code:     "invalid_mcp_response",
			Message:  fmt.Sprintf("decode MCP response: %v", err),
		}
		return res
	}
	if rpc.Error != nil {
		res.StatusCode = 1
		res.Err = &core.Error{
			Category: core.CategoryInvalid,
			Code:     "rpc_error",
			Message:  rpc.Error.Message,
		}
		return res
	}
	if rpc.Result == nil {
		res.StatusCode = 1
		res.Err = &core.Error{Category: core.CategoryInternal, Code: "internal", Message: "empty MCP result"}
		return res
	}

	var text string
	if len(rpc.Result.Content) > 0 {
		text = rpc.Result.Content[0].Text
	}
	if rpc.Result.IsError {
		res.StatusCode = 1
		res.Body = []byte(text)
		res.Err = c.parseMCPError(tool, text)
		return res
	}

	if len(bytes.TrimSpace(rpc.Result.StructuredContent)) > 0 {
		res.Body = slices.Clone(rpc.Result.StructuredContent)
	} else {
		res.Body = []byte(text)
	}
	return res
}

func (c *Client) parseMCPError(tool, text string) *core.Error {
	if fields, msg, ok := parseFieldErrorsText(text); ok {
		return &core.Error{
			Category: core.CategoryInvalid,
			Code:     "invalid_input",
			Message:  msg,
			Fields:   fields,
		}
	}
	if text == core.Internal.Message {
		return &core.Error{
			Category: core.CategoryInternal,
			Code:     core.Internal.Code,
			Message:  text,
		}
	}
	for _, m := range c.mcpErrors[tool] {
		if m.message == text {
			return &core.Error{
				Category: m.category,
				Code:     m.code,
				Message:  text,
			}
		}
	}
	// Fall back to matching against any declared error message on the app.
	for _, m := range c.errsByCode {
		if m.message == text {
			return &core.Error{
				Category: m.category,
				Code:     m.code,
				Message:  text,
			}
		}
	}
	return &core.Error{
		Category: core.CategoryInvalid,
		Message:  text,
	}
}

func parseFieldErrorsText(text string) ([]core.FieldError, string, bool) {
	first, rest, ok := strings.Cut(text, "\n  ")
	if !ok {
		return nil, "", false
	}
	var fields []core.FieldError
	for line := range strings.SplitSeq(rest, "\n  ") {
		field, msg, hasColon := strings.Cut(line, ": ")
		if !hasColon || field == "" {
			return nil, "", false
		}
		fields = append(fields, core.FieldError{Field: field, Message: msg})
	}
	if len(fields) == 0 {
		return nil, "", false
	}
	return fields, first, true
}
