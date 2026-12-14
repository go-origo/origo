# AGENTS.md

Operational guide for AI coding agents and contributors working on `github.com/go-origo/origo`.
For Claude-specific operational notes, see [CLAUDE.md](CLAUDE.md).

## Project Architecture & Package Boundaries

`origo` is a zero-dependency Go 1.27 command execution framework that binds typed Go functions once and runs them consistently across HTTP (+ OpenAPI 3.1.0), CLI, MCP (stdio & Streamable HTTP), WebSocket, gRPC, and direct typed `Call`.

| Package | Path | Responsibility | Dependency Rules |
| --- | --- | --- | --- |
| `origo` | `origo.go`, `env.go` (root package) | Public app entry points: `origo.New(origo.Options[S]{App, Config, Env, EnvPrefix, Configure, Routes})` (applies process + `.env` overrides, runs `Configure`, registers routes, builds and returns `(*S, error)`) and `origo.Run(opts)` (`New` + `Run` + exit on error). `origo.Env` (`NewEnv`, `ReadEnv`, `ReadEnvFile`, `With`, `WithPrefix`, `Export`) parses `.env` with stdlib only and fails closed on invalid/missing values. `origo.Config` has one pointer field per channel (`HTTP *web.Config`, `CLI`, `MCP`, `WS`, `Cron`; nil = channel absent), shared `AppConfig` (Name/Version/Description fill empty channel fields), `Broker core.Broker` shared by dispatchers and WS, `Broadcast []core.EventSpec` for publish-only events, and `Channels []core.Channel` for gRPC and other modules (built-in channels there fail `Build()`). `origo.Register(origo.Module[C, T]{Name, Default, Env, Start})` lets a package (such as a future `origo/hash`) configure itself in every app: `New` applies `Default`, then `NAME_*` env vars, then `Configure` through `origo.Section[C](cfg)`, then `Start`, failing at startup on any error; commands read the state with `Registered.From(ctx)` | Imports `core`, `web`, `cli`, `mcp`, `ws`, `cron`, `internal/boot`, `internal/channel`, and stdlib. The testing package imports it. |
| `core` | `core/` (`core/app.go`, `core/command.go`, `core/errors.go`, `core/input.go`, `core/validate.go`, `core/output.go`, `core/run.go`, `core/schema.go`, `core/lazy.go`, `core/response.go`, `core/pubsub.go`, `core/broker.go`) | Core DSL (`Core[S]`, `Ext[S]`; the app constructor is unexported and reached only through `internal/boot`), build-time reflection & plan compilation, execution pipeline, middleware, resolvers, `Decorate`, `Lazy[T]`, `Sometimes[T]` (absent vs zero input fields), stream commands (`Stream`, `Stream[T].Send`, `StreamCommand.Call` as `iter.Seq2`, `Info.RunStream`; stream contexts are canceled when `Exec` starts shutting down), `SetResponseHeader`/`AddResponseHeader`, `AppValue` (per-app values that `origo` modules read from an invocation ctx), 50-rule recursive validation, typed error categories (8 built-in, plus user-defined kinds via `ErrOf[T]` + a `Kind() ErrKind` method that must name a built-in `Base` every channel falls back on), JSON Schema generation, typed domain events & pub/sub (`Event[T]`, `KeyedEvent[T]`, `Events`, `On`, `Subscribe`, `Broker`, `NewMemoryBroker`, `Fanout`), raw `Handler`, and `Run`/`Exec` lifecycle | Imports only Go stdlib (including `net/http` for raw `Handler`), `internal/channel`, and `openapi`. **Never** imports `web`, `cli`, `mcp`, or `cron`. |
| `internal/boot` | `internal/boot/boot.go` | `boot.New[S](app, channels...)`: the test constructor. `boot.NewWith` binds a fresh dispatcher and the app values read by `core.AppValue` before route registration in `origo.New` and `origo.Run`; `boot.NewWithEvents` is its events-only form. Core registers it through `channel.NewApp`, so core exports no constructor | Imports `core`, `internal/channel`. |
| `internal/channel` | `internal/channel/channel.go` | Sealed `channel.Key` capability token, `Raw`/`Request` transport contracts, `HTTPMounter`/`HTTPReceiver` mounting hooks, struct tag validation (`Check`, `Tag`, `Tagged`, `IsOutside`), and shared `encoding/json/v2` helpers (`JSONOptions`, `MarshalJSON*`, `UnmarshalJSON`) | Stdlib only. Internal package prevents third-party packages from implementing `core.Channel`. |
| `openapi` | `openapi/openapi.go` | OpenAPI 3.1.0 & JSON Schema 2020-12 data types (`Document`, `Operation`, `Schema`, `SecurityScheme`, etc.) | Stdlib only. Shared by `core`, `web`, and extensions (`OnOpenAPI`) without transport coupling. |
| `web` | `web/web.go`, `web/openapi.go` | HTTP `net/http` transport (`web.New`, `web.Handler`, `web.Spec`), RFC 9457 `application/problem+json` error encoding (mux `404`/`405` included), OpenAPI 3.1.0 document generation, graceful drain-then-cancel shutdown, stream commands as Server-Sent Events (headers sent at the first item, so an early failure is still a problem+json), raw `Handler` pass-through, response headers, and `HTTPReceiver` mounting | Imports `core`, `internal/channel`, `internal/term`, `openapi`, and stdlib. |
| `cli` | `cli/cli.go`, `cli/help.go`, `cli/theme.go` | Command-line transport (`cli.New`), flag & positional argument parsing, `--` handling, built-in `help`/`--help`/`-h` rendering, command and flag typo suggestions, `cli.Confirm`/`CLIConfirm` with `--yes`, `CLIFormat`, NDJSON stream output, and indented JSON output. Error messages stay plain text (no ANSI) | Imports `core`, `internal/channel`, `internal/term`, and stdlib. |
| `internal/term` | `internal/term/term.go` | Terminal helpers shared by `cli` help and the `web` startup banner: TTY/color detection, `Sanitize` for untrusted text, `Paint`, boxes | Stdlib only. |
| `mcp` | `mcp/mcp.go`, `mcp/resources.go` | Model Context Protocol (version `2025-03-26`) JSON-RPC 2.0 transport (`mcp.New`, `mcp.Handler`) over stdio (`<app> mcp`) and Streamable HTTP (`POST`/`DELETE`, batch arrays, `202` client responses, `Origin` validation, `Mcp-Session-Id` sessions, `outputSchema`/`structuredContent`, stream tools aggregated as `{"items":[...]}` up to `MaxStreamItems`, resources, prompts, `HTTPMounter` integration) | Imports `core`, `internal/channel`, and stdlib. |
| `cron` | `cron/cron.go`, `cron/schedule.go` | Scheduled job channel (`cron.New`, `ParseSchedule`, `Trigger` returning `ErrJobRunning` for a busy job without `Overlap`; stream commands fail at `Build()`), 5-field and `@every`/`@daily` cron expressions, DST/leap-year-safe scheduling, overlap policies, and coordinated shutdown alongside `web` in `Exec` | Imports `core`, `internal/channel`, and stdlib. |
| `ws` | `ws/ws.go`, `ws/frame.go`, `ws/connection.go`, `ws/pubsub.go` | Zero-dependency RFC 6455 WebSocket channel (`ws.New`, `ws.Handler`): JSON `{"id","method","input"}` calls multiplexed per connection with `MaxInFlight` backpressure, stream `item` frames, `$cancel`, `duplicate_id` rejection, server push via `$subscribe`/`$unsubscribe`/`$topics` backed by `core.Broker` with `MaxPending` (1013 slow-consumer close) and `MaxSubscriptions` limits, `ws:"header=..."`/`ws:"cookie=..."` handshake inputs, `Origin` checks, ping/idle timeout, close codes, `$methods` discovery (`DisableMethods`), `HTTPMounter` integration with `web` | Imports `core`, `internal/channel`, and stdlib. |
| `testing` (`origotest`) | `testing/` (`client.go`, `result.go`, `parity.go`) | Cross-channel test client (`origotest.New(t, origo.Options[S], opts...)`), chained `*Result` assertions (`OK`, `Status`, `JSON`, `JSONEq`, `Category`, `Code`, `Field`, `Header`, `Decode`, `ErrorIs[T]`), and automatic `origotest.Parity` (and `origotest.StreamParity` for stream commands) across `Call`, HTTP (`httptest`), CLI buffers, and MCP Streamable HTTP | Imports `origo`, `core`, `web`, `cli`, `mcp`, `internal/channel`, and stdlib. Nothing in `core` or `origo` imports it. |
| `grpc` (nested module) | `grpc/` (`grpc.go`, `schema.go`, `convert.go`, `proto.go`, own `go.mod`) | Unary and server-streaming gRPC channel on grpc-go: dynamic protobuf descriptors from Go types, `grpc:"field=N"` / `grpc:"header=..."` tags, unknown fields rejected unless `AllowUnknownFields`, category→status mapping (`google.rpc.BadRequest` details), metadata, optional reflection, `grpc.Proto`/`ProtoFiles` export, graceful stop | Separate module so grpc-go stays out of the root `go.mod`; imports `core`, `internal/channel`. Run its checks with `cd grpc && go test ./...` (the `Justfile` does this). |
| `hash` (nested module) | `hash/` (`hash.go`, own `go.mod`) | First `origo.Register` module: password hashing (`Make`, `Check`, `NeedsRehash`; typed `Driver`, strong defaults (argon2id RFC 9106, bcrypt 12), any value the algorithm supports is accepted) and AES-256-GCM `Encrypt`/`Decrypt` with key rotation, configured by `HASH_*` env vars or `origo.Section[hash.Config]` (nested `Argon2`/`Bcrypt` sections), read from the invocation ctx | Separate module so `golang.org/x/crypto` stays out of the root `go.mod`; imports `origo` (via `replace ..` until a tagged release) and stdlib. The `Justfile` runs its checks next to `grpc/`. |
| `examples` (nested module) | `examples/` (`go.mod`, `grpcapp/`, `todoapp/`) | Reference apps; `grpcapp` is an HTTP and unary gRPC app with reflection, health checks, and proto export | Separate module that requires the published `github.com/go-origo/origo` and `.../grpc` versions from GitHub (no `replace`), so it builds like a real consumer and cannot import `internal/`. Bump with `go -C examples get github.com/go-origo/origo@<ver> github.com/go-origo/origo/grpc@<ver> && go -C examples mod tidy`. |
| `cmd/origo-check` | `cmd/origo-check/` (`main.go`, `analyzer.go`) | Zero-dependency Go stdlib static analyzer flagging exported unregistered command and stream functions, unclosed chain builders, discarded `.Branch()` results, `Build`/`Commands`/`web.Spec` calls inside `OnBuild`/`OnOpenAPI` hooks (deadlock), and the Go 1.27.4 `return f(...)` `Result[L]` pattern (opt-outs: `//origo:ignore unregistered`, `//origo:ignore unclosed`) | Stdlib only. |
| `examples/todoapp` | `examples/todoapp/` (`main.go`, `bootstrap`, `config`, `routes`, `ui`, `app`, `auth`, `money`, `ops`, `todos`) | Reference multi-channel application laid out Laravel-style (`main.go` is `origo.Run(bootstrap.Options())`; `config.Origo` holds the `origo.Config`; `routes.Register` the commands) demonstrating extensions, fail-closed auth (`Set` + `OnBuild`), custom `Type`/`Rule`, `InTransform`, `Validate`, `time.Duration`, cookies, CSV export, nested `Call`, `Decorate`, `Lazy`, `SetResponseHeader`, `Cron`, raw `Handler`, `cli.Confirm`, `CLIFormat`, MCP resources/prompts, minimal web UI, and `ExitCode` | Example consumer; demonstrates strict separation of domain commands from transport packages. |

## Development Workflow & `just` Commands

All standard developer tasks are defined in [`Justfile`](Justfile). Format, analysis, lint, test, race, coverage, benchmarks, fuzz discovery, builds, and CI cover the root, `grpc/`, `hash/`, and `examples/` modules.

| Command | Purpose |
| --- | --- |
| `just test` | Run `go test -shuffle=on ./...` in each module |
| `just test-workspace` | Test `grpc/`, `hash/`, and `examples/` against the local modules in a temporary Go workspace |
| `just test-race` | Run `go test -race -shuffle=on -count=1 ./...` |
| `just test-cover` | Run race-enabled tests with atomic coverage and print per-function summary |
| `just bench` | Run all benchmarks with `-benchmem` |
| `just fuzz` | Discover and run short (`3s`) fuzz sweeps across all `Fuzz*` targets (`just fuzz 10s` for longer runs) |
| `just fmt` / `just fmt-check` | Format Go files with `gofmt` or fail with a diff if unformatted |
| `just staticcheck` | Run `staticcheck ./...` using `staticcheck.conf` |
| `just lint` | Run `golangci-lint run ./...` using `.golangci.yml` (v2 schema) |
| `just vuln` | Run `govulncheck ./...` across all modules |
| `just check-commands` | Run `go run ./cmd/origo-check ./...` to check for unregistered commands and unclosed chains |
| `just openapi-codegen-check` | Dump `examples/todoapp` OpenAPI spec and verify `openapi-typescript` + `tsc --noEmit` compatibility |
| `just check` | Fast local gate: `fmt-check`, `staticcheck`, `lint`, `vet`, `test`, `check-commands` |
| `just build` | Verify `go build ./...` in the root, `grpc/`, `hash/`, and `examples/` modules |
| `just ci` | Full local CI parity: `fmt-check`, `staticcheck`, `lint`, `vet`, `vuln`, `check-commands`, `test-cover` (the one race-enabled test run), `test-workspace`, `build`, non-optimized `TestErrorIdentity` |
| `just release-check` | Validate `.golangci.yml` (`golangci-lint config verify`) and `.goreleaser.yml` (`goreleaser check`) |

## Coding Conventions

Follow the Go guidelines maintained for this repository (when present under `docs/go/`):
- [Style Guide](docs/go/STYLE_GUIDE.md)
- [Architecture Guide](docs/go/ARCHITECTURE.md)
- [Patterns Guide](docs/go/PATTERNS.md)
- [Linting Guide](docs/go/LINTING.md)

Core engineering conventions enforced across the codebase:
- **Target Go 1.27 stdlib**: Use modern Go features cleanly (`encoding/json/v2`, `encoding/json/jsontext`, `errors.AsType`, `reflect.TypeFor`, `Type.Fields()`, `slices`, `maps`, `iter.Seq2`, `strings.SplitSeq`, `crypto/rand.Text`, `context.WithoutCancel`).
- **Clear error diagnostics**: Build-time failures record source `file:line` via `n.caller()` (skipping framework and extension frames) and aggregate with `errors.Join`.
- **Sealed first-party contracts**: Transport-only hooks take `channel.Key` as their first parameter so external packages cannot forge or implement `Channel`.
- **Fail-closed defaults**: Unbound exported input fields, unknown JSON object keys, undeclared failures, mixed tagged/untagged outputs, and conflicting shared fields must fail at `Build()` or return safe errors rather than silently leaking or accepting untrusted input.
- **Minimal comments + GoDoc**: Require idiomatic GoDoc on packages and exported symbols; elsewhere keep only non-obvious *why* comments (invariants, compiler workarounds, concurrency or fail-closed rationales) and omit decorative banners (`// ----`) or comments restating *what* the code does.

## Critical Rule: Go 1.27.4 `Result[L]` Error-Conversion Bug

On Go 1.27.4, directly returning a generic function call whose return type is `Result[L]` from a function returning `error` can break interface identity (`==`, `errors.Is`, `errors.AsType`, and type assertions), particularly under certain compiler/optimization combinations:

```go
// WRONG — breaks error identity on Go 1.27.4:
return f(ctx, in)

// REQUIRED — assign to a local variable first:
out, err := f(ctx, in)
return out, err
```

Apply this pattern everywhere `Result[L]` is converted to `error` (commands, middleware, resolvers, and generic wrappers in `core/app.go` and `core/command.go`). Always verify changes touching error or execution paths with:

```bash
go test -gcflags="all=-N -l" -run TestErrorIdentity -count=1 ./...
```

## Performance & Zero-Dependency Rules

1. **Zero external runtime dependencies**: `go.mod` must remain stdlib-only. Never pull in third-party validation, routing, CLI, OpenAPI, or MCP libraries.
2. **Build-time reflection, hot-path execution**: Inspect struct tags, build `inputPlan`, compile validation rules (`compileFieldValidation`), precompute `FieldSet`, pre-build `web` OpenAPI bytes and `mcp` `tools/list` JSON once during `Build()`. Avoid repeated tag parsing, regex compilation, or schema building per request.
3. **Shared JSON marshaling/unmarshaling**: Always use `channel.MarshalJSON`, `channel.MarshalJSONWrite`, `channel.MarshalJSONEncode`, and `channel.UnmarshalJSON` (backed by `channel.JSONOptions()`) so `time.Duration` consistently encodes/decodes as Go duration strings across core and every channel (HTTP, CLI, MCP, WebSocket, cron).
4. **Minimize hot-path allocations**: Keep per-invocation state (resolver results, middleware steps, validation visits) isolated to its own call, pooled or inline where possible, and allocated lazily. Any change to that storage needs `just test-race` and a `just bench` comparison showing no new allocations.

## Testing Requirements

- **Unit & integration tests**: Keep table-driven tests beside each package (`*_test.go`) and cross-transport parity tests in `core/transport_integration_test.go` and `grpc/parity_test.go`. Run `just test` to include both nested modules against their published framework versions, and `just test-workspace` to run them against this checkout.
- **Race safety**: Run `just test-race` before committing; concurrent execution tests (including concurrent `Call`, resolver caching, and HTTP/MCP sessions) must be race-free.
- **Error identity**: Run `go test -gcflags="all=-N -l" -run TestErrorIdentity -count=1 ./...`.
- **Fuzzing & benchmarks**: Run `just fuzz` when modifying parsers, tag checkers, validators, HTTP/CLI/MCP decoders, or JSON handling; run `just bench` to check allocation regressions on hot paths.
- **Package boundaries**: [`architecture_test.go`](architecture_test.go) enforces the Dependency Rules column above. Update its allowlist together with the table.

## Collaboration Rules

- **Respect package boundaries**: Never introduce circular imports or transport leakage into the `core` package or domain command packages.
- **No undocumented architectural drift**: Document major design trade-offs in the relevant package documentation and open questions in [`ROADMAP.md`](ROADMAP.md).
- **Clean working tree**: Never leave temporary build binaries, untracked `coverage.out` files, or unformatted Go files in commits.
- **JS/TS tooling (`bun` only)**: Always use `bun` and `bunx` for OpenAPI TypeScript codegen, any JS/TS scripts, and the separate `website/` repository (`github.com/go-origo/website`, ignored by `.gitignore` when checked out locally inside `origo`). Never run `node`, `npm`, or `npx`, and never commit `package-lock.json`.
