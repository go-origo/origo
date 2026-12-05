# gowuwu

**Write typed Go commands once and run them over HTTP (+ OpenAPI 3.1.0), CLI, MCP, WebSocket, gRPC, and direct Go `Call`.**

`gowuwu` (`github.com/gowuwu/gowuwu/core`) builds Go commands with zero external dependencies. Each command is a Go function taking `(context.Context, Input)` and returning `(Output, core.Result[...])`. Call `Build()` once. It inspects struct tags and compiles input binding, resolver injection, middleware stacks, validation, JSON Schemas, and typed error translation into one execution pipeline shared across HTTP, CLI, MCP, WebSocket, gRPC, Cron, and `Call`.

## Why gowuwu?

Services end up wiring the same domain logic across multiple surfaces: REST routes with OpenAPI docs, an operator CLI, an MCP server for AI tools, scheduled jobs, and background workers running in-process. Write your domain commands once. Keep them in plain Go packages, separate from `web`, `cli`, `mcp`, `cron`, `ws`, and `grpc`.

- **One execution pipeline**: Middleware, resolvers, `InTransform`, validation, and typed failures behave identically on HTTP, CLI, MCP, WebSocket, gRPC, Cron, and typed Go `Call`.
- **Zero external runtime dependencies in the root module**: Built on the Go 1.27 standard library (`encoding/json/v2`, `net/http`, `errors.AsType`, `reflect.TypeFor`, `iter`, `slices`, `maps`).
- **Compiled once at `Build()`**: Struct tags, resolver graphs, 41-rule validation trees, cron schedules, HTTP routes, OpenAPI 3.1.0 specs, and MCP tool schemas are checked and prebuilt when `Build()` runs.
- **Fail-closed defaults**: Clients can never supply `ext:"..."` fields. JSON-accepting endpoints and tools reject unknown keys, while commands without JSON body fields and `NoInput` tools skip body decoding. Undeclared errors turn into safe `500` responses, mixed tagged and untagged outputs fail `Build()`, and extensions enforce global build rules with `Set` and `OnBuild`.
- **Commands and transports only**: `gowuwu` owns commands and channels. Application resources (databases, queues, mailers) stay regular Go fields passed into your services or initialized on demand via `core.Lazy[T]`.

## Installation

Requires **Go 1.27+** (developed with Go 1.27.4):

```bash
go get github.com/gowuwu/gowuwu
```

## Quick Start & Complete Example

See [`examples/todoapp`](examples/todoapp/main.go) for a working multi-channel example.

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
	// Plain Go domain logic, directly unit-testable without gowuwu.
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

Run the example over HTTP, CLI, and MCP:

```bash
# Start HTTP server (serves /v1/..., /openapi.json, and mounted Streamable HTTP MCP at /mcp)
go run ./examples/todoapp

# Invoke via CLI
go run ./examples/todoapp todo create Milk --authorization ada
go run ./examples/todoapp --help

# Run MCP over stdio
go run ./examples/todoapp mcp
```

The demo accepts two tokens, `ada` (user) and `root` (admin); any other token gets `401 invalid_token`. They are for local runs only: set `TODOAPP_USER_TOKEN` and `TODOAPP_ADMIN_TOKEN` to secrets anywhere else.

## Feature & API Overview (v0.4)

### Composition, Chains & Branches

- **`Core[S]` and `Ext[S]`**: Embed `core.Core[App]` in your app struct and `core.Ext[S]` in extensions. Exported extension methods returning `*S` become chainable methods on `App`.
- **Immutable chains**: Every chain starts from the app or a branch and closes with `.Command(fn)`, `.Branch()`, or raw `.Handler(h)`. Unclosed chains, reused chains, empty branches, duplicate addresses, and mutations after `Build()` fail with source `file:line` locations.
- **Channel addressing**: `.HTTP("POST /todos")`, `.CLI("todo create")`, `.MCP("todo_create")`, `.Cron("@every 1h")` (and prefixes before `.Branch()` like `.HTTP("/v1")`, `.CLI("admin")`, `.MCP("admin")`). `Doc` accepts `Summary`, `Description`, and `OperationID`.
- **Typed in-process invocation**: `cmd := app.HTTP(...).Command(fn)` returns `*core.Command[I, O]`. `cmd.Call(ctx, in)` runs middleware, resolvers, `InTransform`, and validation while keeping original Go error identity intact. Pass middleware or resolver inputs to `Call` via `core.WithInput(ctx, mwInput)`.

### Middleware, Metadata & Extensions

- **Cross-channel and per-channel middleware**:
  - `.With(mw)` runs on every channel and `Call`.
  - `.WithHTTP(mw)`, `.WithCLI(mw)`, `.WithMCP(mw)`, and `.WithCron(mw)` run only on their matching channel, contributing inputs and errors only to that channel. `Build()` fails if a channel-scoped middleware covers zero commands on that channel.
  - Inside HTTP middleware or commands, call `core.SetResponseHeader(ctx, name, value)` or `core.AddResponseHeader(ctx, name, value)` to set response headers safely.
- **Extension hooks & primitives**:
  - `Setup(*core.App) error` (optional method on extensions, called once inside `core.New`).
  - `Resolver(name, fn)` registers typed `ext:"name"` providers. Resolvers can depend on other resolvers, run at most once per call via per-call caching, and reject dependency cycles at `Build()`.
  - `Decorate(name, value)` registers a static singleton resolver for `ext:"name"` using a distinct named Go type (non-primitive structs stay unforgeable by clients).
  - `Lazy[T]` (`core.NewLazy(init, closeFn)`) defers opening expensive resources until first `Get(ctx)` call so `app --help` or `web.Spec(app)` never touch external connections.
  - `Type[T](schema)` describes custom `encoding.TextUnmarshaler` / `json.Unmarshaler` types for OpenAPI and MCP schemas.
  - `Rule[T](name, check)` registers typed custom validation rules.
  - `Set(key, value)` attaches inherited branch/command metadata readable via `Info.Value(key)`.
  - `OnBuild(func(*Info) error)` checks every command at `Build()` time (for example, `examples/todoapp/auth` enforces fail-closed authentication unless `.Public()`, `auth.User`, `auth.OptionalUser`, or `.WithAuth()` is used).
  - `OnOpenAPI(func(*openapi.Document))` customizes the generated OpenAPI 3.1.0 document (for example, wiring `securitySchemes`).
  - `Chain(func(*core.App))` lets extensions compose multiple chain operations in one helper method.

### Input Binding, `InTransform`, Validation & `time.Duration`

- **Explicit field sources**: Every exported input field needs `json:"..."`, a channel tag (`http:"path|query|body|header=...|cookie=..."`, `cli:"flag=..."`, `mcp:"header=..."`), `ext:"..."`, or `json:"-"`. Unbound fields and mistyped tags fail `Build()`, even on unattached channels.
- **Execution order per input**: Resolvers (`ext`) -> client field decoding -> re-write `ext` values -> `InTransform(context.Context) error` -> re-write `ext` values again -> tag validation -> `Validate(context.Context) error`.
- **Shared-field guard**: When middleware and a command share a `json` field name, both must agree on type and channel tags. Sharing a field with `InTransform` fails `Build()` (use a resolver instead).
- **41 built-in validation rules** (compiled at `Build()`, recursive across nested structs, slices, arrays, and pointers with cycle protection):
  - Presence: `required`, `omitempty`
  - Comparisons & length (numbers, string rune count, slice/array length, `time.Duration`): `min`, `max`, `len`, `gt`, `gte`, `lt`, `lte`
  - Strings & formats: `oneof`, `email`, `url`, `uuid`, `alpha`, `alphanum`, `numeric`, `ascii`, `startswith`, `endswith`, `contains`, `excludes`, `ip`, `ipv4`, `ipv6`, `cidr`, `hostname`, `fqdn`, `datetime`, `e164`, `semver`, `hexcolor`, `lowercase`, `uppercase`, `regexp`
  - Collections & cross-field: `unique`, `eqfield`, `nefield`, `gtfield`, `gtefield`, `ltfield`, `ltefield`
- **Cross-field validation**: Implement `Validate(context.Context) error` returning `core.FieldError` or `core.ValidationErrors(...)`. Reported field names map straight to channel-visible parameter or flag names.
- **`time.Duration` support**: Encoded and decoded as Go duration strings (e.g., `"1m30s"`) across HTTP, CLI, MCP, and WebSocket via shared `encoding/json/v2` options, validated with Go duration bounds (`validate:"min=1s"`), and documented with a duration regex pattern in OpenAPI/MCP schemas.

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

- **HTTP & OpenAPI 3.1.0 (`web`)**: `web.New(web.Config{...})`, `web.Handler(app)`, `web.Spec(app)`, and raw `app.HTTP(...).Handler(h)` pass-through routes (omitted from OpenAPI). Serves RFC 9457 `application/problem+json` errors (unmatched routes too: `404 not_found`, `405 method_not_allowed` with `Allow`), fixed-order OpenAPI 3.1.0 JSON at the public route `OpenAPIPath` (default `"/openapi.json"`; `info` defaults to `"API"` / `"0.0.0"`), optional API docs via `Docs: &web.DocsConfig{...}` (classic `web.SwaggerUI` by default, or any custom `web.DocsRenderer` reading `web.DocsInfo`), `OperationID` on `core.Doc`, raw `string`/`[]byte` payloads when `Content-Type` is tagged on output structs, middleware response headers via `core.SetResponseHeader`/`AddResponseHeader`, cookies (`http:"cookie=..."`, `http:"header=Set-Cookie"`), `net/http` middleware wrapping, `OnReady(addr)` callback, and drain-then-cancel shutdown (`ShutdownTimeout`, returning `web.ErrShutdownTimeout` if handlers stay open past grace plus cancel wait).
- **CLI (`cli`)**: `cli.New(cli.Config{In, Out, Err, Yes, NoColor, Name, ColorScheme})`. Supports named flags (`--title Milk`, `--title=Milk`, boolean flags), positional fallback for non-outside fields, `--` end-of-flags separator, built-in `help` / `--help` / `-h` for root, prefixes, and commands, "did you mean" suggestions for mistyped commands and flags (plain-text error messages), interactive confirmation prompts via `Set(cli.Confirm, "prompt")` or `CLIConfirm(context.Context) string` (adding `--yes` and returning `CategoryInvalid` with exit code `2` on decline), custom output formatting via `CLIFormat(io.Writer) error`, plus indented JSON output.
- **MCP (`mcp`)**: `mcp.New(mcp.Config{...})`, `mcp.Handler(app)`. Implements MCP `2025-03-26` JSON-RPC 2.0 (`initialize`, `ping`, `tools/list`, `tools/call`, `resources/list`, `resources/read`, `prompts/list`, `prompts/get`) over stdio (`<app> mcp`) and Streamable HTTP (`POST` + `DELETE`, JSON-RPC batch arrays up to 64 requests, HTTP `202 Accepted` on client responses). Emits `outputSchema` and `structuredContent` for object-typed tool results, checks `Origin` against localhost/loopback plus `AllowedOrigins`, tracks `Mcp-Session-Id` sessions, optionally requires `RequireInitialize`, and mounts onto `web` when `Config.Path` is set.
- **Cron (`cron`)**: `cron.New(cron.Config{Location, Overlap, OnError})`, `cron.ParseSchedule(spec)`, and `cron.Trigger(ctx, app, info)` (`cron.ErrJobRunning` when the job is busy and `Overlap` is off). Schedules `.Cron(spec)` commands using standard 5-field expressions or `@every` / `@hourly` / `@daily` / `@midnight` / `@weekly` / `@monthly` / `@yearly` / `@annually`, with DST/leap-year-safe tick calculation, overlap control, fail-closed `Attach` checks, and coordinated shutdown alongside `web` in `Exec`.
- **WebSocket (`ws`)**: Mounts on `web` at `/ws` by default. Clients can multiplex JSON calls and discover methods with `$methods` (`DisableMethods` turns it off). The channel supports binary frames, subprotocols, compression, and graceful drain.

  ```go
  app := core.New(core.App{}, web.New(web.Config{}), ws.New(ws.Config{}))
  app.WS("todo.list").Command(listTodos)
  ```

- **gRPC (`grpc`)**: Exposes unary commands with generated protobuf descriptors, metadata, optional reflection and health checks, TLS, and gzip. Unknown request fields fail with `InvalidArgument` unless `AllowUnknownFields` is set. Install the separate module with `go get github.com/gowuwu/gowuwu/grpc`.

  ```go
  app := core.New(core.App{}, grpc.New(grpc.Config{Reflection: true}))
  app.GRPC("todo.v1.Todos/List").Command(listTodos)
  ```

- **Application runner**: `app.Run() error` catches `SIGINT` and `SIGTERM`, dispatches CLI or MCP subcommands, starts `web`, `cron`, and `grpc` server channels concurrently when no arguments are passed, and returns errors to `main` so `defer` statements still run (pair with `os.Exit(core.ExitCode(err))`).

## Verification & Benchmarks

Development tasks run via [`Justfile`](Justfile):

```bash
just check                # gofmt check, staticcheck, golangci-lint, go vet, go test, gowuwu-check
just check-commands       # zero-dep cmd/gowuwu-check: unregistered commands, unclosed chains, discarded .Branch(), Go 1.27.4 Result returns
just openapi-codegen-check # dumps example OpenAPI spec and verifies openapi-typescript + tsc --noEmit
just ci                   # full local CI parity: check gates, one -race run with coverage (+ coverage.html), build, non-optimized error identity test
just bench                # measures command dispatch, input decoding, validation, and HTTP/CLI/MCP throughput & allocations
just stress               # HTTP & mounted MCP saturation stress test with oha
just load                 # constant-QPS HTTP & mounted MCP load test with latency correction (oha)
just fuzz                 # short fuzz sweeps across all Fuzz* targets
just release-check        # verifies .golangci.yml and .goreleaser.yml
```

## Documentation

- [Architecture Decisions (`docs/ARCHITECTURE_DECISIONS.md`)](docs/ARCHITECTURE_DECISIONS.md): rationale and trade-offs for v0.4 design decisions
- [Roadmap (`ROADMAP.md`)](ROADMAP.md): shipped v0.4 scope, deferred items, and open questions
- [Go 1.27 Reproducer (`docs/reproducers/go127-result-identity`)](docs/reproducers/go127-result-identity/README.md): minimal standalone reproducer for the `Result[L]` interface-conversion bug
- [Contributing Guide (`CONTRIBUTING.md`)](CONTRIBUTING.md): local workflow, conventions, testing, and PR checklist
- [Agent Guide (`AGENTS.md`)](AGENTS.md) & [Claude Notes (`CLAUDE.md`)](CLAUDE.md): package boundaries, Go 1.27 invariants, and automation rules
- [Original Design Draft (`IDEADX.md`)](IDEADX.md): historical v0.3 design notes (Italian)
- [Code of Conduct (`CODE_OF_CONDUCT.md`)](CODE_OF_CONDUCT.md) & [License (`LICENSE`)](LICENSE)

## Branch Map

One branch per major design/implementation milestone (`main` tracks the latest release via fast-forward):

| Branch | Contents |
| --- | --- |
| `main` | Tracks the latest stable version (`v0.4`) |
| `v0.4` | Production v0.4 implementation: zero-dep `core` package (`core/`), 41-rule recursive validation, HTTP/OpenAPI 3.1.0, CLI, MCP stdio & Streamable HTTP, `cron` scheduler, `cmd/gowuwu-check`, `examples/todoapp`, tooling & docs |
| `v0.3.1` | v0.3 prototype plus per-channel middleware, `auth.OptionalUser`, and fail-closed auth check |
| `v0.3` | v0.3 design in `IDEADX-0.3.md` and prototype in `gowuwu/` and `example/` |
| `v0.2` | v0.2 design in `IDEADX.md` and `CONCEPTS.md`, prototype in `gowuwu/`, `example/`, `playground/`, `checks/` |
| `v0.1` | Deprecated initial exploration (`prototypes/v0.1-deprecated/`, `prototypes/errtypes/`, `examples/`) |
