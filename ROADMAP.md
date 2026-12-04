# gowuwu Roadmap

This roadmap reflects the current state of **`gowuwu` v0.4**, clearly separating delivered capabilities, intentionally deferred features, and open architectural questions.

For the rationale behind v0.4 architectural choices, see [`docs/ARCHITECTURE_DECISIONS.md`](docs/ARCHITECTURE_DECISIONS.md).

## Completed in v0.4

### Core Engine & Contracts
- Generic app composition (`Core[S]`, `Ext[S]`, `New`) with immutable fluent chains and branches (`HTTP`, `CLI`, `MCP`, `Doc`, `With`, `WithHTTP`, `WithCLI`, `WithMCP`, `Set`, `Chain`, `Branch`, `Command`)
- Build-time validation with source `file:line` diagnostics (`Build() error`, frozen after build)
- Sealed first-party channel contract via `internal/channel.Key`
- Typed in-process command execution (`Command[I, O].Call`, `WithInput`, `Current`)
- Extension primitives (`Setup`, `Resolver` with per-call memoization & cycle detection, `Type`, `Rule`, `OnBuild`, `OnOpenAPI`)
- Transport-agnostic error categories (`Invalid`, `Unauthenticated`, `Forbidden`, `NotFound`, `Conflict`, `Limited`, `Unavailable`, `Timeout`, `Internal`), typed signatures (`NoErrors`, `Err`..`Err8`), structured payload/header fields, and `ExitCode(err)`
- Shared-field consistency validation and `InTransform` guard across middleware and commands
- Go 1.27 `Result[L]` error-identity workaround backed by non-optimized `TestErrorIdentity` coverage
- `Run() error` and `Exec(ctx, args...) error` with clean `SIGINT`/`SIGTERM` signal cancellation

### Input, Validation & Schemas
- Precompiled per-channel `inputPlan` and `FieldSet` (zero runtime tag parsing on hot paths)
- 20 built-in validation rules (`required`, `omitempty`, `min`, `max`, `len`, `gt`, `gte`, `lt`, `lte`, `oneof`, `email`, `url`, `uuid`, `alpha`, `alphanum`, `numeric`, `ascii`, `startswith`, `endswith`, `contains`)
- Recursive validation for nested structs, slices, arrays, and pointers with cycle detection
- `InTransform(context.Context) error` (preserving `ext` resolver values) and cross-field `Validate(context.Context) error` with channel-aware field name remapping
- `time.Duration` Go-string JSON marshaling/unmarshaling (`channel.JSONOptions`), validation bounds, and JSON Schema pattern
- Shared JSON Schema 2020-12 & OpenAPI 3.1.0 schema generation (`openapi` package + `Schemas`)

### First-Party Transports
- **HTTP & OpenAPI (`web`)**: `net/http` routing, RFC 9457 `application/problem+json` errors, deterministic OpenAPI 3.1.0 spec (`web.Spec`, `OpenAPIPath`), custom status/header/cookie outputs, raw `string`/`[]byte` responses when `Content-Type` is set, `net/http` middleware wrapping, `OnReady`, drain-then-cancel graceful shutdown (`ErrShutdownTimeout`), and `HTTPReceiver` mounting
- **CLI (`cli`)**: named flags, positional arguments, `--` separator, built-in `help`/`--help`/`-h` (root, prefix, and command), and indented JSON output
- **MCP (`mcp`)**: MCP `2025-03-26` JSON-RPC 2.0 (`initialize`, `ping`, `tools/list`, `tools/call`) over stdio (`<app> mcp`) and Streamable HTTP (`POST`/`DELETE`, `Origin` validation, TTL/LRU `Mcp-Session-Id` sessions, `RequireInitialize`, `Config.Path` mounting on `web`)

### Example, Tooling & DX
- Complete multi-channel reference app in [`examples/todoapp`](examples/todoapp/main.go) (`auth`, `money`, `ops`, `todos`)
- `Justfile`, `.golangci.yml` (v2), `.goreleaser.yml` (v2), GitHub Actions CI & release workflows, ADRs, and contributor/agent guides

## Intentionally Deferred (Post-v0.4)

These features were deliberately kept out of v0.4 to keep the core small, predictable, and zero-dependency (detailed in [ADR-009](docs/ARCHITECTURE_DECISIONS.md#adr-009-deferred-features)):

- **gRPC transport** (would live in a separate Go module to preserve zero dependencies in root `go.mod`; requires prototyping `api.proto` field-number stability and CI compatibility checks)
- **Streaming & WebSockets** (server-sent events, bidirectional streams, WebSocket upgrades alongside the request/response command pipeline)
- **Cron / scheduled command triggers** (in-process scheduler integration vs external schedulers invoking CLI/HTTP)
- **Middleware-injected response headers** (currently outputs own response headers; HTTP-only middleware can wrap `web.Config.Middleware`)
- **Channel-specific input/output lifecycle methods** (e.g., interactive CLI confirmation prompts or custom CLI table formatters)
- **Raw `net/http.Handler` escape hatches on the `App` chain** (currently supported via `web.Handler(app)` composition on an outer `http.ServeMux` or `web.Config.Middleware`)
- **Static singleton decoration helper** (e.g., Elysia-style `decorate` for `ext`; already achievable with a constant `Resolver`, may earn a convenience helper later)

## Open Architectural Questions

1. **Lazy startup for `--help` / single-command CLI invocations**: Under the *Direttore d'orchestra* model ([ADR-001](docs/ARCHITECTURE_DECISIONS.md#adr-001-direttore-dorchestra-scope)), `gowuwu` does not own database or mailer lifecycles. If `main` eagerly connects to a database before calling `app.Run()`, even `app --help` triggers that connection. Documenting idiomatic lazy initialization patterns (or lightweight lifecycle helpers outside core) remains open for evaluation.
2. **Typed channels on `App` vs `gowuwu.New(...)`**: Today channels are passed to `gowuwu.New(app, channels...)` ([ADR-003](docs/ARCHITECTURE_DECISIONS.md#adr-003-channel-registration-via-new--sealed-channel-interface)). Revisit only if Go's type system or real-world usage makes compile-time channel gating worth the added boilerplate and loss of runtime channel flexibility.
3. **Detecting unregistered command functions**: Forgetting to call `.Command(svc.Method)` leaves a method unexposed without a compile-time error. Explore whether optional static analysis (`go/analysis`) or convention-based build tests are the best fit.
4. **Upstream Go 1.27 `Result[L]` issue tracking**: Reduce the `Result[L]` generic error-conversion bug ([ADR-008](docs/ARCHITECTURE_DECISIONS.md#adr-008-go-127-resultl-interface-conversion-workaround)) to a minimal standalone reproducer, test across Go releases, and track an upstream Go issue once verified.
5. **MCP protocol evolution**: Evaluate adding SSE streaming responses, JSON-RPC request batches (currently single-object JSON-RPC requests only), resources/prompts, and structured tool output schemas as the MCP specification matures.
