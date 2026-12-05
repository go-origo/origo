# Architecture Decisions (v0.4)

Nine core design decisions behind `gowuwu` v0.4, covering the problem context, chosen design, and rejected alternatives.

---

## ADR-001: Direttore d'orchestra Scope

**Status**: Accepted

### Context

Where does the framework stop and user code begin? (See [`IDEADX.md`](../IDEADX.md), section 10.1.) One model runs the entire application lifecycle, opening and closing databases, mailers, caches, and background worker pools (*"il padrone del teatro"*). The other skips resource ownership. It coordinates commands and channels only (*"il direttore d'orchestra"*).

Look at `todoapp --help`. If `main()` connects to a database eagerly before `app.Run()`, printing CLI help opens a DB connection for no reason.

### Decision

`gowuwu` takes the **Direttore d'orchestra** scope:

- `gowuwu` manages **commands, execution pipelines, and transport channels** (`http`, `cli`, `mcp`, and `Call`).
- **Per-call dependencies** (such as the authenticated `auth.User`) enter through `ext:"..."` resolvers and live inside command inputs.
- **Application-scoped dependencies** (databases, mailers, HTTP clients) remain plain Go struct fields on user services (e.g., `todos.Service`). User code constructs, lazily initializes, and closes them in `main()`.
- `Extension.Setup(*core.App)` stays side-effect-free (no network connections) so `Build()`, `web.Spec(app)`, and CLI `--help` can always run offline.

### Rationale & Alternatives

- **Rejected: Full DI container ("padrone del teatro")**: Commands would have to register every resource dependency with the framework, bloating signatures or pulling in string/reflect service locators and adding heavy code to `core`.
- **Trade-off**: User code handles lazy resource setup when CLI `--help` must skip external connections. In exchange, `gowuwu` stays small, idiomatic, and dependency-free.

---

## ADR-002: Transport-Agnostic Error Categories, `Result[L]` & `ExitCode`

**Status**: Accepted

### Context

Commands run over HTTP, CLI, MCP, WebSocket, gRPC, Cron, and in-process `Call`. Hardcoding HTTP status codes like `404` or `409` into domain errors couples business packages to `net/http`, forcing edits across every error type whenever another transport joins.

### Decision

- Domain failures embed one of **8 transport-agnostic categories** defined in `core/errors.go`: `Invalid`, `Unauthenticated`, `Forbidden`, `NotFound`, `Conflict`, `Limited`, `Unavailable`, `Timeout` (plus `CategoryInternal` reserved for undeclared errors and panics).
- Each command, middleware, and resolver declares its public failures in its Go signature via `NoErrors` or `Err[A]`..`Err8[A..H]` (aliases of `Result[L]`).
- Each channel maps categories to its own wire format:
  - `web` maps categories to RFC 9457 `application/problem+json` HTTP statuses (`400`, `401`, `403`, `404`, `409`, `429`, `503`, `504`, `500`), with per-error exceptions via struct tags such as `` `http:"status=402"` ``.
  - `core.ExitCode(err)` maps categories to fixed CLI process exit codes: `0` (nil), `1` (internal/other), `2` (`Invalid`), `3` (`Unauthenticated`), `4` (`Forbidden`), `5` (`NotFound`), `6` (`Conflict`), `7` (`Limited`), `8` (`Unavailable`), `9` (`Timeout`).
  - `mcp` converts public errors into JSON-RPC tool results with `isError: true`.
- Undeclared errors and panics are logged via `slog` and converted to `core.Internal` so internal details never leak to clients.

### Rationale & Alternatives

- **Rejected: Per-channel error tags without categories** (e.g., `` `http:"status=404" cli:"exit=5"` ``): Every error type, including errors inside reusable third-party extensions, would have to know about every channel. Categories supply sensible defaults everywhere while keeping tag overrides available when needed.

---

## ADR-003: Channel Registration via `New` & Sealed `Channel` Interface

**Status**: Accepted

### Context

`gowuwu` ships first-party channels (`web`, `cli`, `mcp`, `cron`, `ws`, and the nested-module `grpc`) while preventing external packages from forging half-wired custom transports that skip tag checks, schema generation, or security rules.

### Decision

- Channels pass variadically to `core.New(app, web.New(...), cli.New(...), mcp.New(...))`.
- The `core.Channel` interface requires `Attach(channel.Key, *Built) error`, where `channel.Key` lives in `internal/channel`. Because Go enforces `internal/` import visibility at compile time, external packages cannot import `internal/channel` or name `channel.Key` in source code to implement `Channel` or invoke channel-only methods (`Info.Run`, `Core.Channel`, `ReadJSON`, `ChannelError`, `HTTPMounter`, `HTTPReceiver`).
- Core checks channel struct tags (`http`, `cli`, `mcp`) via `channel.Check` even when a channel is absent from `New`, catching typos across shared domain structs.
- Cross-channel HTTP mounting (such as `mcp.Config.Path` mounting onto `web`) uses a two-phase `Build()`: first every channel's `Attach` runs, then `HTTPReceiver.Mount` attaches all `HTTPMounter` handlers onto `web`'s mux.

### Rationale & Alternatives

- **Rejected: Embedding channels inside the `App` struct** (like extensions): That gives compile-time errors for `.MCP(...)` when MCP is absent, at the cost of Go field/method name collisions, `[App]` generic boilerplate per channel, broken `Chain(func(*core.App))` access to per-channel methods, and an `App` type locked out of reuse across HTTP-only tests and CLI-only binaries.

---

## ADR-004: Per-Channel Middleware & Fail-Closed `Set` / `OnBuild`

**Status**: Accepted

### Context

Two requirements came out of v0.3 prototyping:
1. Some middleware (e.g., an MCP-only `reason` audit parameter or HTTP-only rate/header logic) belongs on one channel only without polluting inputs, validation, or OpenAPI/CLI schemas on the others.
2. Security policies such as authentication must fail closed: forgetting `.WithAuth()` on a command that takes no `auth.User` must stop startup so an unauthenticated endpoint cannot ship by accident.

### Decision

- Core includes channel-scoped middleware methods beside `.With(...)`: **`.WithHTTP(...)`**, **`.WithCLI(...)`**, and **`.WithMCP(...)`**. Each command compiles a distinct `View` per exposed channel (plus `""` for `Call`). Channel-scoped middleware runs and contributes inputs or errors only to its target view. `Build()` fails if a `With<Channel>` covers zero commands on that channel.
- Core includes **`.Set(key, value)`** (comparable non-nil metadata keys inherited down branches, read via `Info.Value(key)`) and **`OnBuild(func(*Info) error)`** hooks run for every registered command during `Build()`.
- Extensions combine `Info.UsesExt(...)`, `Info.Value(...)`, and `OnBuild(...)` to enforce fail-closed rules at startup (shown in `examples/todoapp/auth`, which rejects any command that omits `.WithAuth()`, `auth.User`, `auth.OptionalUser`, and `.Public()`).

### Rationale & Alternatives

- **Rejected: Single global middleware checking `Current(ctx).Channel` at runtime**: The middleware's input fields and errors still land in every channel's schema and validate on channels that do not need them.
- **Rejected: Baking auth concepts into core**: Auth belongs in extensions. Putting `Set` and `OnBuild` in `core` covers auth, tenancy, rate limits, and compliance checks with one mechanism.

---

## ADR-005: `Run() error` & `Serve` Drain-then-Cancel Shutdown

**Status**: Accepted

### Context

Calling `os.Exit` inside `app.Run()` skips `defer` cleanup in `main()` such as closing database pools or flushing telemetry. Graceful HTTP shutdown also needs two phases. In-flight requests need a grace window to finish, yet hung handlers cannot stall exit forever or touch closed pools once `main()` starts tearing down.

### Decision

- **`Core.Run() error`** listens for `os.Interrupt` (`SIGINT`) and `syscall.SIGTERM` via `signal.NotifyContext`, resets signal handling via `context.AfterFunc(ctx, stop)` (so a second signal kills the process immediately), delegates to `Exec(ctx, os.Args[1:]...)`, and returns `nil` when signal cancellation alone stopped execution (`onlyCanceled(err)`). It **never calls `os.Exit`**. Callers print the error and exit with `os.Exit(core.ExitCode(err))` after their `defer` blocks run.
- **`web.Server.Serve`** implements **drain-then-cancel** shutdown:
  1. Binds the TCP listener and calls optional `Config.OnReady(addr)` before serving.
  2. Uses an internal `reqCtx` (`BaseContext`) independent of the signal `ctx`, so in-flight HTTP handlers keep an active context on the first signal.
  3. On `ctx.Done()`, calls `srv.Shutdown(grace)` for up to `Config.ShutdownTimeout` (default `10s`) to reject new connections and drain running requests.
  4. Calls `cancelReqs()` (and `srv.Close()` if `Shutdown` failed) so handlers that outlasted the grace window receive context cancellation.
  5. Waits briefly (up to `min(ShutdownTimeout/2, 2s)`) for the tracked `inFlight` counter to reach zero, returning a wrapped `web.ErrShutdownTimeout` if handlers stay stuck.
- CLI commands and `mcp` stdio (`app mcp`) receive the signal-bound `ctx` directly and stop when `SIGINT` or `SIGTERM` arrives.

### Rationale & Alternatives

- **Rejected: Canceling HTTP request contexts immediately on `SIGTERM`**: Rolling deploys drop healthy in-flight requests on the floor before they finish.
- **Rejected: Returning right after `srv.Shutdown` timeout**: Background request goroutines keep hitting closed DB connections with no cancellation signal. Running `cancelReqs()` plus a short `inFlight` settle window gives handlers bounded time to unwind before `main()` closes resources.

---

## ADR-006: `time.Duration` Go-String Pattern & Shared `JSONOptions`

**Status**: Accepted

### Context

Go's `encoding/json` encodes `time.Duration` as raw nanosecond integers, while humans, CLIs, OpenAPI clients, and LLMs expect readable Go duration strings like `"1m30s"` or `"500ms"`. With `encoding/json/v2`, a framework can attach shared custom marshalers via `json.Options`.

### Decision

- `internal/channel` defines one shared `jsonOpts` (`channel.JSONOptions()`) and wrapper functions (`MarshalJSON`, `MarshalJSONWrite`, `MarshalJSONEncode`, `UnmarshalJSON`) used across `core`, `web`, `cli`, and `mcp`.
- `time.Duration` marshals as `d.String()` and unmarshals from JSON strings via `time.ParseDuration` (with JSON `null` decoding to `0` and non-string values rejected).
- Textual inputs (HTTP path/query/header/cookie, CLI flags/args) also parse `time.Duration` via `time.ParseDuration`.
- Validation rules (`min`, `max`, `gt`, `gte`, `lt`, `lte`) parse Go duration literals at `Build()` time and compare `time.Duration` values directly.
- Schema generation (`core/schema.go`) emits `type: "string"`, `pattern: "^-?([0-9]+(\\.[0-9]+)?(ns|us|µs|μs|ms|s|m|h))+$"`, and `example: "1m30s"`.
- `Retry-After` HTTP header tags reject `time.Duration` at `Build()` because RFC 9110 expects delta-seconds (an `int`), not `"1m0s"`.

### Rationale & Alternatives

- **Rejected: Nanosecond integers or ISO-8601 durations**: Nanosecond integers are hostile in CLI/MCP/HTTP payloads. ISO-8601 (`PT1M30S`) needs a bespoke parser and splits away from Go's native `time.ParseDuration` and `Duration.String()`.

---

## ADR-007: Shared-Field Consistency & `InTransform` Guard

**Status**: Accepted

### Context

Middleware and commands can declare the same `json` field name, such as `teamId` checked by permission middleware and read by a command. What happens if they disagree? When types or channel sources mismatch, or `InTransform` mutates the field, auth checks inspect one value while the command runs on another (TOCTOU / authorization bypass).

### Decision

- During `Build()`, `plan.input` merges fields across all middleware, resolvers, and the command for each channel view:
  - Shared `json` names (matched case-insensitively to prevent collisions) must share the **exact same canonical name, Go type, and channel tags** across every input struct, or `Build()` fails.
  - Outside fields (`header`, `cookie`, `flag`) in middleware or resolvers **cannot also carry a `json` tag**, blocking untrusted body or MCP arguments from spoofing credentials or headers.
  - **Shared-field + `InTransform` guard**: If two different input types share a `json` field name and **either** type implements `InTransform(context.Context) error`, `Build()` fails and directs the developer to use a `Resolver` instead.
- Inside `call.fill`, `ext` resolver values are written both before and after `InTransform` so `InTransform` can never forge or erase trusted resolver outputs.
- **Same input type in middleware and command** (INFO-01): the guard above only compares *different* types, so one type may serve both. Its `InTransform` then runs once per fill: with the context the middleware receives, and again with the context the middleware passes to `next`. `InTransform` must therefore be deterministic and must not read context values a middleware can add or replace; otherwise the middleware checks one value and the command runs on another. Caller-dependent values belong in a `Resolver`. This is documented, not enforced: `Build()` cannot see what `InTransform` reads.

### Rationale & Alternatives

- **Rejected: Allowing `InTransform` on shared fields with a docs warning**: Too easy to violate by mistake on permission fields like `teamId` or `orgSlug`. Failing at `Build()` cuts off that entire class of authorization bugs.

---

## ADR-008: Go 1.27 `Result[L]` Interface-Conversion Workaround

**Status**: Accepted

### Context

Signatures carry declared failures at compile time through `type Result[L failures] interface{ error }`. That choice hits a Go 1.27.4 compiler bug, isolated in [`docs/reproducers/go127-result-identity`](reproducers/go127-result-identity/README.md):

- Inside a **generic** function, an `N:1` conversion of a multi-value call (`return f(ctx, in)` from a function returning `(O, error)`, or the named-result form `out, err = f(ctx, in); return`) leaves the `Result[L]` itab in the returned `error` when `L` involves a type parameter. `multiExpr` in `cmd/compile/internal/noder/reader.go` keeps an `OCONVNOP` where `exprConv` would emit `OCONVIFACE`.
- The `error` then fails `==`, `errors.Is`, direct type assertions, and `errors.AsType` against the original value, while `%T`, `reflect.TypeOf`, and `errors.As` still look right. `nil` is unaffected.
- In the isolated reproducer, the bug shows with default optimization and with `-gcflags="all=-N -l"`. Single-value forwarding (`return m(in)`) and non-generic multi-value forwarding are not affected.

### Decision

- Every framework call site that forwards a generic `(O, Result[L])` call as `(O, error)` (`core/app.go` middleware and resolver wrappers, `core/command.go` command wrapper) **must bind the results with a short declaration first**, so the return takes the `N:N` path that emits `runtime.typeAssert`:
  ```go
  out, failed := f(ctx, in)
  return out, failed
  ```
- [`core/error_identity_test.go`](../core/error_identity_test.go) (`TestErrorIdentity`) tests `nil`, value failures, wrapped pointer failures, and untyped sentinel errors across commands, resolvers, `With`, and every channel's per-channel middleware. `examples/todoapp`, `examples/grpcapp`, and `grpc/` have their own `TestErrorIdentity`.
- Both `Justfile` (`just ci`) and GitHub Actions (`.github/workflows/ci.yml`, `.github/workflows/release.yml`) run, in each module:
  ```bash
  go test -gcflags="all=-N -l" -run TestErrorIdentity -count=1 ./...
  ```
- `cmd/gowuwu-check` (`just check-commands`) flags the direct `return f(...)` form wherever the returned `Result` mentions a type parameter and the function returns `error` in that position. It does not flag the named-result assignment form; `TestErrorIdentity` covers that.
- The reproducer's `TestDirectReturnIdentityMismatch` asserts the broken behavior, so it starts failing on a fixed toolchain. That is the signal to drop this rule.

### Rationale & Alternatives

- **Rejected: Dropping `Result[L]` and registering errors with runtime method calls**: Loses compile-time signature documentation and forces callers to repeat error lists outside the function signature. The local-variable assignment has zero runtime cost and CI guards it continuously.

---

## ADR-009: Deferred Features

**Status**: Partially superseded (unary gRPC and unary WebSocket are implemented)

### Context

`IDEADX.md` (sections 10.8 and 10.10) listed several features beyond core command execution: gRPC, streaming/WebSockets, cron scheduling, middleware-set response headers, channel-specific input/output hooks, and raw `net/http` handlers on the app chain.

In the follow-up feature pass, `cron` scheduling (with multi-server coordination in `Exec`), `core.SetResponseHeader`/`core.AddResponseHeader`, `cli.Confirm`/`CLIConfirm` (with `--yes`) and `CLIFormat`, raw `http.Handler` registration via `Handler`, `Decorate`, and `core.Lazy[T]` were implemented without violating the zero-dependency root module rule.

### Decision

Unary gRPC lives in the nested `github.com/gowuwu/gowuwu/grpc` Go module. Its grpc-go and protobuf dependencies stay out of the root module. The channel builds protobuf descriptors when the app builds and uses explicit field numbers for stable schemas. The root and nested modules run in CI.

The gRPC channel supports TLS, gzip, and the optional standard health service. It reports `NOT_SERVING` before draining RPCs.

Unary WebSocket lives in the root `ws` package. Each text or binary JSON message is a unary call. The channel supports `$methods` discovery, subprotocol negotiation, and permessage-deflate without context takeover.

On shutdown, `web` calls `channel.HTTPDrainer` on mounted channels before shutting down HTTP. The mounted WebSocket server stops accepting calls and closes each connection with `1001` once its calls finish. It rejects new handshakes with HTTP `503` for the rest of its lifetime. A standalone `ws.Handler` closes with `1001` and cancels its calls when its request context ends. Hijacked handlers, including raw HTTP handlers, can use the full `web.ShutdownTimeout` before request contexts are cancelled.

Streaming lifecycles remain deferred.

| Deferred Feature | Rationale for Deferral | Current Workaround / Alternative |
| --- | --- | --- |
| **Streaming** | Command signatures are unary `(I) -> (O, Result[L])`. Streaming (SSE, MCP SSE streams, gRPC server streaming, WebSocket push) needs separate lifecycle, backpressure, and OpenAPI/MCP semantics. | Use `app.HTTP(...).Handler(h)` or compose custom handlers alongside `web.Handler(app)` on an outer `http.ServeMux`. |

### Rationale & Alternatives

Shipping a dependency-free `core` alongside HTTP/OpenAPI, CLI, and MCP gives v0.4 contracts time to settle before new transports or hooks widen the API surface. Hold off on extras for now. Each deferred item can get its own ADR later without breaking v0.4 guarantees.
