# gowuwu Roadmap

Status of **`gowuwu` v0.4**: shipped features, items deferred past v0.4, and open design questions.

See [`docs/ARCHITECTURE_DECISIONS.md`](docs/ARCHITECTURE_DECISIONS.md) for the reasoning behind v0.4 trade-offs.

## Completed in v0.4

### Core Engine & Contracts
- Generic app composition (`Core[S]`, `Ext[S]`, `New`) with immutable chains and branches (`HTTP`, `CLI`, `MCP`, `Cron`, `Doc` with `OperationID`, `With`, `WithHTTP`, `WithCLI`, `WithMCP`, `WithCron`, `Set`, `Chain`, `Branch`, `Command`, raw `Handler`)
- Build-time checks with source `file:line` diagnostics (`Build() error`, frozen after build)
- Sealed first-party channel contract via `internal/channel.Key`
- Typed in-process command execution (`Command[I, O].Call`, `WithInput`, `Current`)
- Extension primitives (`Setup`, `Resolver` with per-call memoization & cycle detection, `Decorate`, `Type`, `Rule`, `OnBuild`, `OnOpenAPI`)
- Middleware-controlled HTTP response headers via `core.SetResponseHeader` and `core.AddResponseHeader`
- Lazy resource lifecycle helper `core.Lazy[T]` (`NewLazy`, `Get`, `Close`) skipping initialization on `--help` or `web.Spec` runs
- Transport-agnostic error categories (`Invalid`, `Unauthenticated`, `Forbidden`, `NotFound`, `Conflict`, `Limited`, `Unavailable`, `Timeout`, `Internal`), typed signatures (`NoErrors`, `Err`..`Err8`), structured payload/header fields, and `ExitCode(err)`
- Shared-field consistency checks and `InTransform` guard across middleware and commands (a type shared by middleware and command must keep `InTransform` deterministic, see [ADR-007](docs/ARCHITECTURE_DECISIONS.md#adr-007-shared-field-consistency--intransform-guard))
- Go 1.27 `Result[L]` error-identity workaround backed by non-optimized `TestErrorIdentity` coverage and standalone reproducer [`docs/reproducers/go127-result-identity`](docs/reproducers/go127-result-identity/README.md)
- `Run() error` and `Exec(ctx, args...) error` with concurrent multi-server orchestration (`web` + `cron`) and `SIGINT`/`SIGTERM` signal cancellation

### Input, Validation & Schemas
- Precompiled per-channel `inputPlan` and `FieldSet` (zero runtime tag parsing on hot paths)
- 41 built-in validation rules (`required`, `omitempty`, `min`, `max`, `len`, `gt`, `gte`, `lt`, `lte`, `oneof`, `email`, `url`, `uuid`, `alpha`, `alphanum`, `numeric`, `ascii`, `startswith`, `endswith`, `contains`, `excludes`, `ip`, `ipv4`, `ipv6`, `cidr`, `hostname`, `fqdn`, `datetime`, `e164`, `semver`, `hexcolor`, `lowercase`, `uppercase`, `regexp`, `unique`, `eqfield`, `nefield`, `gtfield`, `gtefield`, `ltfield`, `ltefield`)
- Recursive validation for nested structs, slices, arrays, and pointers with cycle detection
- `InTransform(context.Context) error` (preserving `ext` resolver values) and cross-field `Validate(context.Context) error` with channel-aware field name remapping
- `time.Duration` Go-string JSON marshaling/unmarshaling (`channel.JSONOptions`), validation bounds, and JSON Schema pattern
- Shared JSON Schema 2020-12 & OpenAPI 3.1.0 schema generation (`openapi` package + `Schemas`, including `format`, `pattern`, and `uniqueItems` mappings)

### First-Party Transports
- **HTTP & OpenAPI (`web`)**: `net/http` routing, RFC 9457 `application/problem+json` errors (mux `404`/`405` included), fixed-order OpenAPI 3.1.0 spec (`web.Spec`, `OpenAPIPath`, `OperationID`), optional Docs UI, raw `http.Handler` routes via `Handler`, custom status/header/cookie outputs, middleware response headers, raw `string`/`[]byte` responses when `Content-Type` is set, `net/http` middleware wrapping, `OnReady`, drain-then-cancel graceful shutdown (`ErrShutdownTimeout`), and `HTTPReceiver` mounting
- **CLI (`cli`)**: named flags, positional arguments, `--` separator, built-in `help`/`--help`/`-h` (root, prefix, command, and `help --help`), command and flag typo suggestions, plain-text error messages, build errors reported together, interactive confirmation prompts (`cli.Confirm` / `CLIConfirm` with automatic `--yes` and exit code `2` on decline), custom formatting via `CLIFormat`, and indented JSON output
- **MCP (`mcp`)**: MCP `2025-03-26` JSON-RPC 2.0 (`initialize`, `ping`, `tools/list`, `tools/call`, `resources/list`, `resources/read`, `prompts/list`, `prompts/get`) over stdio (`<app> mcp`) and Streamable HTTP (`POST`/`DELETE`, JSON-RPC batch arrays up to 64 items, HTTP `202` on client responses, `Origin` checks, TTL/LRU `Mcp-Session-Id` sessions, `RequireInitialize`, `outputSchema` + `structuredContent`, `Config.Path` mounting on `web`)
- **WebSocket (`ws`)**: zero-dependency RFC 6455 channel, JSON `{"id","method","input"}` calls multiplexed per connection with `MaxInFlight` backpressure, handshake header/cookie inputs, `Origin` checks, ping/idle timeout, `$methods` discovery (`DisableMethods`), binary JSON frames, subprotocols, permessage-deflate, and graceful drain through `web` mounting.
- **gRPC (`grpc`)**: unary RPCs, dynamic protobuf schemas with unknown fields rejected by default (`AllowUnknownFields`), metadata, optional server reflection, TLS, gzip, health checks, graceful shutdown, and `grpc.Proto` export. The nested Go module keeps gRPC dependencies out of the root module.
- **Cron (`cron`)**: scheduled job execution via `cron.New`, 5-field expressions and macros (`@every`, `@hourly`, `@daily`, `@midnight`, `@weekly`, `@monthly`, `@yearly`, `@annually`), DST/leap-year-safe next-tick calculation, overlap control, `cron.Trigger` (with `cron.ErrJobRunning`), and fail-closed `Attach` checks

### Example, Tooling & DX
- Zero-dependency static analyzer [`cmd/gowuwu-check`](cmd/gowuwu-check/main.go) (`just check-commands`): unregistered commands, unclosed chains, discarded `.Branch()` results, and the Go 1.27.4 `return f(...)` `Result[L]` pattern; cgo-aware via `CompiledGoFiles`; `//gowuwu:ignore unregistered` and `//gowuwu:ignore unclosed` opt-outs
- OpenAPI 3.1.0 client TypeScript codegen verification (`just openapi-codegen-check` with `openapi-typescript` + `tsc --noEmit`)
- Working multi-channel example in [`examples/todoapp`](examples/todoapp/main.go) (`auth`, `money`, `ops`, `todos`) with web playground UI
- `Justfile`, `staticcheck.conf`, `.golangci.yml` (v2), `.goreleaser.yml` (v2), GitHub Actions CI & release workflows, ADRs, Fumadocs website, and contributor/agent guides

## Planned

Candidates that keep the zero-dependency, one-command-every-channel design.

### Low cost
- **Testing package** (`gowuwutest`): a client that runs the same command through `Call`, HTTP (`httptest`), CLI, and MCP, with a small set of assertions (status, JSON path, `ErrorIs[T]`, category), so apps can verify cross-channel parity.
- **Per-command timeout**: `.Timeout(d)` on a chain that cancels the command context and returns `CategoryTimeout` on every channel.
- **Presence-aware input** (`core.Opt[T]`): tells an absent field apart from a zero value (for PATCH-style updates), generated as a non-required schema property.
- **Per-command body limit**: override `web.Config.MaxBodyBytes` for one command.
- **Command listing**: a built-in `<app> commands [--json]` that lists every command and its per-channel binding (HTTP route, CLI name, MCP tool, cron schedule) from `core.Built`.
- **More validation rules**: `ulid`, `base64`, `json`, `mac`, `timezone`, `multipleof`, `digits`, and date bounds (`before`/`after`), compiled at build time like the existing rules.

### Needs design
- **Rate limiting**: transport-agnostic middleware returning `CategoryLimited`, keyed by a resolver, backed by an in-memory stdlib token bucket. Decide whether it ships in `core` or as an example extension.
- **Validation labels and messages**: a `label:"..."` tag (and custom messages) for human-readable field names in errors, consistent with per-channel field name remapping.
- **Clock in context**: a `Now(ctx)` clock with freeze/travel helpers in the testing package, so `cron` schedules and time-dependent commands can be tested without waiting.

## Deferred Past v0.4

Streaming lifecycles remain deferred (see [ADR-009](docs/ARCHITECTURE_DECISIONS.md#adr-009-deferred-features)).

- **Streaming commands** (a `core.Stream[T]` command shape for gRPC server streaming, WebSocket server push, and MCP SSE response streams)

## Open Architectural Questions

1. **Typed channels on `App` vs `core.New(...)`**: Today channels pass into `core.New(app, channels...)` ([ADR-003](docs/ARCHITECTURE_DECISIONS.md#adr-003-channel-registration-via-new--sealed-channel-interface)). Revisit only if Go's type system or production usage makes compile-time channel gating worth the extra boilerplate and loss of runtime channel flexibility.
2. **Upstream Go 1.27 `Result[L]` issue tracking**: Submit the standalone reproducer in [`docs/reproducers/go127-result-identity`](docs/reproducers/go127-result-identity/README.md) upstream and verify across subsequent Go toolchain releases before removing the `out, err := ...` guard ([ADR-008](docs/ARCHITECTURE_DECISIONS.md#adr-008-go-127-resultl-interface-conversion-workaround)).
