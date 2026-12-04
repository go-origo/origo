# gowuwu

**Define typed Go commands once and run them across HTTP (+ OpenAPI 3.1.0), CLI, MCP, and direct Go `Call`.**

`gowuwu` is a zero-dependency Go 1.27 command execution framework (`package core` at `github.com/gowuwu/gowuwu/core`). A command is an ordinary Go function taking `(context.Context, Input)` and returning `(Output, core.Result[...])`. `gowuwu` compiles input binding, resolver injection, middleware chains, validation, schema generation, and typed error translation once at `Build()` time, then runs every call through one consistent pipeline.

## Why gowuwu?

Applications routinely expose the same domain operations over multiple interfaces: REST endpoints with OpenAPI documentation, an operator CLI, an MCP server for AI tools, and background workers invoking functions in-process. `gowuwu` eliminates transport duplication while keeping domain commands decoupled from HTTP, CLI, and MCP:

- **Single execution pipeline**: Middleware, resolvers, `InTransform`, validation, and typed failures behave identically on HTTP, CLI, MCP, and typed Go `Call`.
- **Zero external runtime dependencies**: Built purely on the Go 1.27 standard library (`encoding/json/v2`, `net/http`, `errors.AsType`, `reflect.TypeFor`, `iter`, `slices`, `maps`).
- **Build-time reflection & compiled plans**: Struct tags, resolver graphs, validation trees, HTTP routes, OpenAPI 3.1.0 specs, and MCP tool schemas are validated and precompiled once during `Build()`.
- **Fail-closed by design**: Untrusted clients can never supply `ext:"..."` fields, unknown JSON keys are rejected on JSON-accepting endpoints and tools (commands without JSON body fields or `NoInput` tools skip body decoding), undeclared errors become safe `500` internal errors, mixed tagged/untagged outputs fail `Build()`, and extensions can enforce global build invariants via `Set` + `OnBuild`.
- **Orchestrator, not container**: `gowuwu` owns commands and channels, while application resources (databases, queues, mailers) stay ordinary Go code passed into your services.

## Installation

Requires **Go 1.27+** (developed with Go 1.27.4):

```bash
go get github.com/gowuwu/gowuwu
```

## Quick Start & Complete Example

A complete runnable multi-channel application lives in [`examples/todoapp`](examples/todoapp/main.go).

### 1. Compose your `App` with extensions

```go
package app

import (
	"github.com/gowuwu/gowuwu/core"
	"github.com/gowuwu/gowuwu/examples/todoapp/auth"
	"github.com/gowuwu/gowuwu/examples/todoapp/money"
	"github.com/gowuwu/gowuwu/examples/todoapp/ops"
)

type App struct {
	core.Core[App]
	auth.Auth[App]     // adds .WithAuth(), .WithRole(), .Public(), ext:"auth", OnBuild, OnOpenAPI
	ops.Ops[App]       // adds .WithLog(), .WithLimit(), .WithOps()
	money.Support[App] // registers custom Money Type + "positive" Rule
}

func New(authCfg auth.Config, channels ...core.Channel) *App {
	return core.New(App{Auth: auth.New[App](authCfg)}, channels...)
}
```

### 2. Write transport-agnostic domain commands

```go
type Todo struct {
	ID    int    `json:"id"`
	Title string `json:"title"`
	By    string `json:"by"`
}

type NewTodo struct {
	Title string    `json:"title" validate:"required,max=100"`
	User  auth.User `ext:"auth"` // populated only by the auth resolver, never by the client
}

func (in *NewTodo) InTransform(context.Context) error {
	in.Title = strings.TrimSpace(in.Title)
	return nil
}

type Created struct {
	Status   int    `http:"status=201"`
	Location string `http:"header=Location"`
	Todo     `result:"*"`
}

type NoCredit struct {
	core.Forbidden[NoCredit] `http:"status=402" message:"no credit left"`
}

type NameTaken struct {
	core.Conflict[NameTaken] `code:"title_taken"`
	Name                     string `json:"name"`
}

func (e NameTaken) Error() string { return fmt.Sprintf("%q is taken", e.Name) }

func (s *Service) Create(_ context.Context, in NewTodo) (Created, core.Err2[NoCredit, NameTaken]) {
	// ordinary Go domain logic — directly unit-testable without gowuwu
}
```

### 3. Wire channels and run

```go
func main() {
	a := app.New(
		auth.Config{FindUser: findUser},
		web.New(web.Config{Addr: ":8080", Title: "Todos", Version: "0.4.0"}),
		cli.New(cli.Config{}),
		mcp.New(mcp.Config{Path: "/mcp", Name: "todoapp", Version: "0.4.0"}),
	)

	todo := &todos.Service{}
	v1 := a.HTTP("/v1").WithLog().Branch()

	create := v1.HTTP("POST /todos").CLI("todo create").MCP("todo_create").
		Doc(core.Doc{Summary: "Create a todo"}).
		Command(todo.Create)

	admin := v1.HTTP("/admin").CLI("admin").MCP("admin").WithRole("admin").Branch()
	admin.HTTP("DELETE /todos").CLI("delete-all").MCP("delete_all").Command(todo.DeleteAll)

	// Pass create.Call directly to background queues without coupling them to gowuwu:
	// _, _ = create.Call(auth.WithUser(ctx, user), todos.NewTodo{Title: "Milk"})
	_ = create

	if err := a.Run(); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(core.ExitCode(err))
	}
}
```

Run the example across all three channels:

```bash
# Start HTTP server (serves /v1/..., /openapi.json, and mounted Streamable HTTP MCP at /mcp)
go run ./examples/todoapp

# Invoke via CLI
go run ./examples/todoapp todo create Milk --authorization ada
go run ./examples/todoapp --help

# Run MCP over stdio
go run ./examples/todoapp mcp
```

## Feature & API Overview (v0.4)

### Composition, Chains & Branches

- **`Core[S]` and `Ext[S]`**: Embed `core.Core[App]` in your app struct and `core.Ext[S]` in extensions. Exported extension methods returning `*S` become chainable fluent methods on `App`.
- **Immutable chains**: Every chain starts from the app or a branch and closes with `.Command(fn)` or `.Branch()`. Unclosed chains, reused chains, empty branches, duplicate addresses, and mutations after `Build()` are caught with source `file:line` locations.
- **Channel addressing**: `.HTTP("POST /todos")`, `.CLI("todo create")`, `.MCP("todo_create")` (and prefixes before `.Branch()` like `.HTTP("/v1")`, `.CLI("admin")`, `.MCP("admin")`).
- **Typed in-process invocation**: `cmd := app.HTTP(...).Command(fn)` returns `*core.Command[I, O]`. `cmd.Call(ctx, in)` runs middleware, resolvers, `InTransform`, and validation, preserving original Go error identity. Use `core.WithInput(ctx, mwInput)` to supply middleware/resolver inputs to `Call`.

### Middleware, Metadata & Extensions

- **Cross-channel and per-channel middleware**:
  - `.With(mw)` runs on every channel and `Call`.
  - `.WithHTTP(mw)`, `.WithCLI(mw)`, and `.WithMCP(mw)` run — and contribute inputs/errors — only on their respective channel. Build fails if a channel-scoped middleware covers no commands on that channel.
- **Extension hooks & primitives**:
  - `Setup(*core.App) error` (optional method on extensions, called once inside `core.New`).
  - `Resolver(name, fn)` registers typed `ext:"name"` providers; resolvers can depend on other resolvers, run at most once per call (cached per call), and reject cycles at `Build()`.
  - `Type[T](schema)` describes custom `encoding.TextUnmarshaler` / `json.Unmarshaler` types for OpenAPI and MCP schemas.
  - `Rule[T](name, check)` registers typed custom validation rules.
  - `Set(key, value)` attaches inherited branch/command metadata readable via `Info.Value(key)`.
  - `OnBuild(func(*Info) error)` validates every command at `Build()` time (for example, `examples/todoapp/auth` enforces fail-closed authentication unless `.Public()`, `auth.User`, `auth.OptionalUser`, or `.WithAuth()` is used).
  - `OnOpenAPI(func(*openapi.Document))` customizes the generated OpenAPI 3.1.0 document (for example, wiring `securitySchemes`).
  - `Chain(func(*core.App))` lets extensions compose multiple chain operations in one helper method.

### Input Binding, `InTransform`, Validation & `time.Duration`

- **Explicit field sources**: Every exported input field must declare `json:"..."`, a channel tag (`http:"path|query|body|header=...|cookie=..."`, `cli:"flag=..."`, `mcp:"header=..."`), `ext:"..."`, or `json:"-"`. Unbound fields and mistyped tags (even for unattached channels) fail `Build()`.
- **Execution order per input**: Resolvers (`ext`) → client field decoding → re-write `ext` values → `InTransform(context.Context) error` → re-write `ext` values again → tag validation → `Validate(context.Context) error`.
- **Shared-field guard**: When middleware and a command share a `json` field name, both must agree on type and channel tags, and sharing a field with `InTransform` fails `Build()` (use a resolver instead).
- **20 built-in validation rules** (compiled at `Build()`, recursive across nested structs, slices, arrays, and pointers with cycle protection):
  - Presence: `required`, `omitempty`
  - Comparisons & bounds (numbers, string rune length, slice/array length, `time.Duration`): `min`, `max`, `len`, `gt`, `gte`, `lt`, `lte`
  - Strings: `oneof`, `email`, `url`, `uuid`, `alpha`, `alphanum`, `numeric`, `ascii`, `startswith`, `endswith`, `contains`
- **Cross-field validation**: Implement `Validate(context.Context) error` returning `core.FieldError` or `core.ValidationErrors(...)`; field names are automatically mapped to channel-visible parameter/flag names.
- **`time.Duration` support**: Encoded and decoded as Go duration strings (e.g., `"1m30s"`) across HTTP, CLI, and MCP via shared `encoding/json/v2` options, validated with Go duration bounds (`validate:"min=1s"`), and documented with a duration regex pattern in OpenAPI/MCP schemas.

### Typed Errors & Categories

Errors embed one of 8 public categories (`Invalid`, `Unauthenticated`, `Forbidden`, `NotFound`, `Conflict`, `Limited`, `Unavailable`, `Timeout`) and are declared in command, middleware, and resolver signatures using `NoErrors` or `Err`..`Err8`:

| Category | Default HTTP Status | `core.ExitCode` |
| --- | --- | --- |
| `CategoryInvalid` | `400` | `2` |
| `CategoryUnauthenticated` | `401` | `3` |
| `CategoryForbidden` | `403` | `4` |
| `CategoryNotFound` | `404` | `5` |
| `CategoryConflict` | `409` | `6` |
| `CategoryLimited` | `429` | `7` |
| `CategoryUnavailable` | `503` | `8` |
| `CategoryTimeout` | `504` | `9` |
| `CategoryInternal` (undeclared / panic) | `500` | `1` |

- Override HTTP status with `` `http:"status=402"` ``, error code with `` `code:"..."` ``, default message with `` `message:"..."` ``, or dynamic message by implementing `Error() string`.
- Attach structured error payload fields (`json:"..."`) and HTTP response headers (`http:"header=Retry-After"`).

### Channels & Lifecycle

- **HTTP & OpenAPI 3.1.0 (`web`)**: `web.New(web.Config{...})`, `web.Handler(app)`, `web.Spec(app)`. Serves RFC 9457 `application/problem+json` errors, deterministic OpenAPI 3.1.0 JSON at `OpenAPIPath` (default `"/openapi.json"`), raw `string`/`[]byte` payloads when `Content-Type` is tagged on output structs, cookies (`http:"cookie=..."`, `http:"header=Set-Cookie"`), `net/http` middleware wrapping, `OnReady(addr)` callback, and drain-then-cancel shutdown (`ShutdownTimeout`, returning `web.ErrShutdownTimeout` if handlers outlive grace + cancel wait).
- **CLI (`cli`)**: `cli.New(cli.Config{Out})`. Supports named flags (`--title Milk`, `--title=Milk`, boolean flags), positional fallback for non-outside fields, `--` end-of-flags separator, built-in `help` / `--help` / `-h` for root, prefixes, and commands, and indented JSON output.
- **MCP (`mcp`)**: `mcp.New(mcp.Config{...})`, `mcp.Handler(app)`. Implements MCP `2025-03-26` JSON-RPC 2.0 (`initialize`, `ping`, `tools/list`, `tools/call`) over both stdio (`<app> mcp`) and Streamable HTTP (`POST` + `DELETE`). HTTP enforces `Origin` validation (localhost/loopback + `AllowedOrigins`), manages `Mcp-Session-Id` sessions, optionally enforces `RequireInitialize`, and mounts directly onto `web` when `Config.Path` is set.
- **Application runner**: `app.Run() error` handles `SIGINT`/`SIGTERM`, dispatches CLI/MCP subcommands or starts the server when invoked with no arguments, and returns errors cleanly so `defer` statements in `main` always execute (pair with `os.Exit(core.ExitCode(err))`).

## Verification & Benchmarks

Development tasks are driven via [`Justfile`](Justfile):

```bash
just check          # gofmt check, go vet, golangci-lint, go test
just ci             # full local CI parity including -race, coverage (+ coverage.html), and non-optimized error identity test
just bench          # measures command dispatch, input decoding, validation, and HTTP/CLI/MCP throughput & allocations
just stress         # HTTP & mounted MCP saturation stress test with oha
just load           # constant-QPS HTTP & mounted MCP load test with latency correction (oha)
just fuzz           # short fuzz sweeps across all Fuzz* targets
just release-check  # verifies .golangci.yml and .goreleaser.yml
```

## Documentation

- [Architecture Decisions (`docs/ARCHITECTURE_DECISIONS.md`)](docs/ARCHITECTURE_DECISIONS.md) — Rationale and trade-offs for all v0.4 design decisions
- [Roadmap (`ROADMAP.md`)](ROADMAP.md) — Delivered v0.4 scope, deferred features, and open questions
- [Contributing Guide (`CONTRIBUTING.md`)](CONTRIBUTING.md) — Local workflow, conventions, testing, and PR checklist
- [Agent Guide (`AGENTS.md`)](AGENTS.md) & [Claude Notes (`CLAUDE.md`)](CLAUDE.md) — Package boundaries, Go 1.27 invariants, and automation rules
- [Original Design Draft (`IDEADX.md`)](IDEADX.md) — Historical v0.3 design exploration (Italian)
- [Code of Conduct (`CODE_OF_CONDUCT.md`)](CODE_OF_CONDUCT.md) & [License (`LICENSE`)](LICENSE)

## Branch Map

One branch per major design/implementation milestone (`main` tracks the latest release via fast-forward):

| Branch | Contents |
| --- | --- |
| `main` | Tracks the latest stable version (`v0.4`) |
| `v0.4` | Production v0.4 implementation: zero-dep `core` package (`core/`), 20-rule recursive validation, HTTP/OpenAPI 3.1.0, CLI, MCP stdio & Streamable HTTP, `examples/todoapp`, tooling & docs |
| `v0.3.1` | v0.3 prototype plus per-channel middleware, `auth.OptionalUser`, and fail-closed auth check |
| `v0.3` | v0.3 design in `IDEADX-0.3.md` and prototype in `gowuwu/` and `example/` |
| `v0.2` | v0.2 design in `IDEADX.md` and `CONCEPTS.md`, prototype in `gowuwu/`, `example/`, `playground/`, `checks/` |
| `v0.1` | Deprecated initial exploration (`prototypes/v0.1-deprecated/`, `prototypes/errtypes/`, `examples/`) |
