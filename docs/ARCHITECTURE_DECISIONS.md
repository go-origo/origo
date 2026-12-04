# Architecture Decisions (v0.4)

This document records the nine core architectural decisions governing `gowuwu` v0.4, including context, rationale, and rejected alternatives.

---

## ADR-001: Direttore d'orchestra Scope

**Status**: Accepted

### Context

Every command framework faces a boundary question (discussed in [`IDEADX.md`](../IDEADX.md), section 10.1): should the framework own the entire application lifecycle — opening and closing databases, mailers, caches, and background workers (*"il padrone del teatro"*) — or should it only orchestrate commands and channels (*"il direttore d'orchestra"*)?

A concrete pressure point is `todoapp --help`: if `main()` opens a database eagerly before `app.Run()`, requesting help triggers unnecessary connections.

### Decision

`gowuwu` adopts the **Direttore d'orchestra** scope:

- `gowuwu` manages **commands, execution pipelines, and transport channels** (`http`, `cli`, `mcp`, and `Call`).
- **Per-call dependencies** (such as the authenticated `auth.User`) enter through `ext:"..."` resolvers and live inside command inputs.
- **Application-scoped dependencies** (databases, mailers, HTTP clients) remain ordinary Go struct fields on user services (e.g., `todos.Service`) and are constructed, lazily initialized, and closed by user code in `main()`.
- `Extension.Setup(*core.App)` must remain side-effect-free (no network connections) so `Build()`, `web.Spec(app)`, and CLI `--help` can always run offline.

### Rationale & Alternatives

- **Alternative considered — Full DI container ("padrone del teatro")**: Would require commands to declare every resource dependency to the framework (bloating command signatures or introducing string/reflect service locators) and significantly growing core complexity.
- **Trade-off**: Users remain responsible for lazy resource initialization when CLI `--help` must avoid connecting to external services, while `gowuwu` stays small, idiomatic, and zero-dependency.

---

## ADR-002: Transport-Agnostic Error Categories, `Result[L]` & `ExitCode`

**Status**: Accepted

### Context

Commands run over HTTP, CLI, MCP, and in-process `Call`. Hardcoding HTTP status codes (e.g., `404`, `409`) directly into domain errors couples domain packages to HTTP and forces every error type to be updated whenever a new transport is added.

### Decision

- Domain failures embed one of **8 transport-agnostic categories** defined in `core/errors.go`: `Invalid`, `Unauthenticated`, `Forbidden`, `NotFound`, `Conflict`, `Limited`, `Unavailable`, `Timeout` (plus `CategoryInternal` reserved for undeclared errors and panics).
- Each command, middleware, and resolver declares its public failures directly in its Go signature via `NoErrors` or `Err[A]`..`Err8[A..H]` (aliases of `Result[L]`).
- Each channel maps categories to its own wire semantics:
  - `web` maps categories to RFC 9457 `application/problem+json` HTTP statuses (`400`, `401`, `403`, `404`, `409`, `429`, `503`, `504`, `500`), allowing per-error exceptions via struct tags such as `` `http:"status=402"` ``.
  - `core.ExitCode(err)` maps categories to deterministic CLI process exit codes: `0` (nil), `1` (internal/other), `2` (`Invalid`), `3` (`Unauthenticated`), `4` (`Forbidden`), `5` (`NotFound`), `6` (`Conflict`), `7` (`Limited`), `8` (`Unavailable`), `9` (`Timeout`).
  - `mcp` translates public errors into JSON-RPC tool results with `isError: true`.
- Undeclared errors and panics are logged via `slog` and converted to `core.Internal` so internal details never leak to clients.

### Rationale & Alternatives

- **Alternative considered — Per-channel error tags without categories** (e.g., `` `http:"status=404" cli:"exit=5"` ``): Forces every error type — including errors in reusable third-party extensions — to know about every channel. Categories give clean defaults everywhere while still allowing targeted tag overrides.

---

## ADR-003: Channel Registration via `New` & Sealed `Channel` Interface

**Status**: Accepted

### Context

`gowuwu` supports three built-in channels (`web`, `cli`, `mcp`) while ensuring external packages cannot forge half-integrated custom transports that bypass tag checks, schema generation, or security guarantees.

### Decision

- Channels are passed variadically to `core.New(app, web.New(...), cli.New(...), mcp.New(...))`.
- The `core.Channel` interface requires `Attach(channel.Key, *Built) error`, where `channel.Key` lives in `internal/channel`. Because Go enforces `internal/` package import visibility at compile time, external packages cannot import `internal/channel` or name `channel.Key` in Go source code to implement `Channel` or invoke channel-only methods (`Info.Run`, `Core.Channel`, `ReadJSON`, `ChannelError`, `HTTPMounter`, `HTTPReceiver`).
- Core validates channel struct tags (`http`, `cli`, `mcp`) via `channel.Check` even when a channel is not passed to `New`, preventing silent typos across shared domain structs.
- Cross-channel HTTP mounting (specifically `mcp.Config.Path` mounting onto `web`) uses a two-phase `Build()`: first every channel's `Attach` runs, then `HTTPReceiver.Mount` mounts all `HTTPMounter` handlers onto `web`'s mux.

### Rationale & Alternatives

- **Alternative considered — Embedding channels inside the `App` struct** (like extensions): Would give compile-time errors for `.MCP(...)` when MCP is omitted, but causes Go field/method name collisions, adds `[App]` generic boilerplate per channel, breaks `Chain(func(*core.App))` access to per-channel methods, and makes it impossible to reuse one `App` type across HTTP-only tests and CLI-only binaries.

---

## ADR-004: Per-Channel Middleware & Fail-Closed `Set` / `OnBuild`

**Status**: Accepted

### Context

Two real-world requirements emerged from v0.3 prototyping:
1. Some middleware (e.g., an MCP-only `reason` audit parameter or HTTP-only rate/header logic) must apply only to one channel without polluting inputs, validation, or OpenAPI/CLI schemas of other channels.
2. Security policies such as authentication must be **fail-closed**: forgetting `.WithAuth()` on a command that does not accept `auth.User` must fail startup rather than silently exposing an unauthenticated endpoint.

### Decision

- Core provides channel-scoped middleware methods alongside `.With(...)`: **`.WithHTTP(...)`**, **`.WithCLI(...)`**, and **`.WithMCP(...)`**. Each command compiles a distinct `View` per exposed channel (plus `""` for `Call`); channel-scoped middleware runs and contributes inputs/errors only to its target view. `Build()` fails if a `With<Channel>` covers zero commands on that channel.
- Core provides **`.Set(key, value)`** (comparable non-nil metadata keys inherited down branches, read via `Info.Value(key)`) and **`OnBuild(func(*Info) error)`** hooks executed for every registered command during `Build()`.
- Extensions combine `Info.UsesExt(...)`, `Info.Value(...)`, and `OnBuild(...)` to enforce fail-closed invariants at startup (demonstrated by `examples/todoapp/auth`, which rejects any command that neither requires `auth.User`, accepts `auth.OptionalUser`, nor explicitly declares `.Public()`).

### Rationale & Alternatives

- **Alternative considered — Single global middleware checking `Current(ctx).Channel` at runtime**: Still exposes the middleware's input fields and errors to every channel's schema and validates them on channels that do not need them.
- **Alternative considered — Baking auth concepts into core**: Violates the separation between core and extensions; `Set` + `OnBuild` solves fail-closed policy enforcement generally for auth, tenancy, rate limits, and compliance checks.

---

## ADR-005: `Run() error` & `Serve` Drain-then-Cancel Shutdown

**Status**: Accepted

### Context

Calling `os.Exit` inside `app.Run()` skips `defer` cleanup in `main()` (such as closing database pools or flushing telemetry). Additionally, HTTP graceful shutdown must handle two distinct phases: giving in-flight requests a clean grace period while still ensuring hung handlers cannot block shutdown forever or keep using resources after `main()` starts tearing them down.

### Decision

- **`Core.Run() error`** listens for `os.Interrupt` (`SIGINT`) and `syscall.SIGTERM` via `signal.NotifyContext`, resets signal handling via `context.AfterFunc(ctx, stop)` (so a second signal terminates immediately), delegates to `Exec(ctx, os.Args[1:]...)`, and returns `nil` if termination was caused purely by signal cancellation (`onlyCanceled(err)`). It **never calls `os.Exit`**; callers print the error and exit with `os.Exit(core.ExitCode(err))` after their `defer`s run.
- **`web.Server.Serve`** implements **drain-then-cancel** shutdown:
  1. Binds the TCP listener and invokes optional `Config.OnReady(addr)` before serving.
  2. Uses an internal `reqCtx` (`BaseContext`) independent of the signal `ctx`, so in-flight HTTP handlers are **not** immediately canceled on the first signal.
  3. On `ctx.Done()`, calls `srv.Shutdown(grace)` for up to `Config.ShutdownTimeout` (default `10s`) to reject new connections and drain running requests.
  4. Calls `cancelReqs()` (and `srv.Close()` if `Shutdown` failed) so any handlers that outlived the grace period receive context cancellation.
  5. Waits briefly (up to `min(ShutdownTimeout/2, 2s)`) for the tracked `inFlight` counter to reach zero, returning a wrapped `web.ErrShutdownTimeout` if handlers remain stuck.
- CLI commands and `mcp` stdio (`app mcp`) receive the signal-bound `ctx` directly and stop cleanly on `SIGINT`/`SIGTERM`.

### Rationale & Alternatives

- **Alternative considered — Canceling HTTP request contexts immediately on `SIGTERM`**: Aborts healthy in-flight requests during rolling deploys instead of draining them gracefully.
- **Alternative considered — Returning immediately after `srv.Shutdown` timeout**: Leaves background request goroutines accessing closed DB connections without any signal to abort; `cancelReqs()` + short `inFlight` settle window gives handlers a bounded chance to unwind before `main()` closes resources.

---

## ADR-006: `time.Duration` Go-String Pattern & Shared `JSONOptions`

**Status**: Accepted

### Context

Go's `encoding/json` historically encodes `time.Duration` as raw nanosecond integers, whereas humans, CLIs, OpenAPI clients, and LLMs strongly prefer readable Go duration strings like `"1m30s"` or `"500ms"`. Meanwhile, `encoding/json/v2` lets frameworks define uniform custom marshalers/unmarshalers via `json.Options`.

### Decision

- `internal/channel` defines a single shared `jsonOpts` (`channel.JSONOptions()`) and wrapper functions (`MarshalJSON`, `MarshalJSONWrite`, `MarshalJSONEncode`, `UnmarshalJSON`) used across core, `web`, `cli`, and `mcp`.
- `time.Duration` marshals as `d.String()` and unmarshals from JSON strings via `time.ParseDuration` (with JSON `null` decoding to `0` and non-string values rejected).
- Textual inputs (HTTP path/query/header/cookie, CLI flags/args) also parse `time.Duration` via `time.ParseDuration`.
- Validation rules (`min`, `max`, `gt`, `gte`, `lt`, `lte`) parse Go duration literals at `Build()` time and compare `time.Duration` values directly.
- Schema generation (`core/schema.go`) emits `type: "string"`, `pattern: "^-?([0-9]+(\\.[0-9]+)?(ns|us|µs|μs|ms|s|m|h))+$"`, and `example: "1m30s"`.
- `Retry-After` HTTP header tags reject `time.Duration` at `Build()` because RFC 9110 expects delta-seconds (an `int`), not `"1m0s"`.

### Rationale & Alternatives

- **Alternative considered — Nanosecond integers or ISO-8601 durations**: Nanoseconds are hostile in CLI/MCP/HTTP APIs; ISO-8601 (`PT1M30S`) requires a bespoke parser and diverges from Go's native `time.ParseDuration` / `Duration.String()`.

---

## ADR-007: Shared-Field Consistency & `InTransform` Guard

**Status**: Accepted

### Context

Middleware and commands can both declare an input field with the same `json` name (for example, `teamId` checked by a permission middleware and consumed by the command). If middleware and command disagree on the field's type or channel source, or if one mutates the field via `InTransform`, security checks could inspect a different value than the command executes on (TOCTOU / authorization bypass).

### Decision

- During `Build()`, `plan.input` merges fields across all middleware, resolvers, and the command for each channel view:
  - Shared `json` names (matched case-insensitively to prevent collisions) must have the **exact same canonical name, Go type, and channel tags** across every input struct; otherwise `Build()` fails.
  - Outside fields (`header`, `cookie`, `flag`) in middleware or resolvers **cannot also carry a `json` tag**, preventing untrusted body/MCP arguments from spoofing credentials or headers.
  - **Shared-field + `InTransform` guard**: If two different input types share a `json` field name and **either** type implements `InTransform(context.Context) error`, `Build()` fails and directs the developer to use a `Resolver` instead.
- Inside `call.fill`, `ext` resolver values are written both before and after `InTransform` so `InTransform` can never forge or erase trusted resolver outputs.

### Rationale & Alternatives

- **Alternative considered — Allowing `InTransform` on shared fields with a documentation warning**: Too easy to violate accidentally on permission-bearing fields like `teamId` or `orgSlug`. Failing at `Build()` eliminates an entire class of authorization bugs.

---

## ADR-008: Go 1.27 `Result[L]` Interface-Conversion Workaround

**Status**: Accepted

### Context

`gowuwu` uses a generic error-constraint interface `type Result[L failures] interface{ error }` so command, middleware, and resolver signatures carry their declared failures in the type system without runtime boilerplate. On Go 1.27.4, directly returning a generic function call returning `Result[L]` from a wrapper returning `error` (e.g., `return f(ctx, in)`) can corrupt interface identity, causing `==`, `errors.Is`, `errors.AsType`, or type assertions to fail — especially under non-optimized compilation (`-gcflags="all=-N -l"`).

### Decision

- Every framework call site that invokes a generic function returning `Result[L]` and returns `error` (`core/app.go` middleware wrapper, `core/app.go` resolver wrapper, `core/command.go` command wrapper) **must assign the result to a local variable before returning**:
  ```go
  out, failed := f(ctx, in)
  return out, failed
  ```
- [`core/error_identity_test.go`](../core/error_identity_test.go) (`TestErrorIdentity`) explicitly tests `nil`, value failures, wrapped pointer failures, and untyped sentinel errors across commands, resolvers, `With`, `WithHTTP`, `WithCLI`, and `WithMCP`.
- Both `Justfile` (`just ci`) and GitHub Actions (`.github/workflows/ci.yml`, `.github/workflows/release.yml`) run:
  ```bash
  go test -gcflags="all=-N -l" -run TestErrorIdentity -count=1 ./...
  ```

### Rationale & Alternatives

- **Alternative considered — Removing `Result[L]` and registering errors with runtime method calls**: Loses compile-time signature documentation and forces callers to repeat error lists outside the function signature. The local-variable workaround has zero runtime cost and is guarded permanently by CI.

---

## ADR-009: Deferred Features

**Status**: Accepted

### Context

`IDEADX.md` (section 10.8 and 10.10) listed several potential features beyond core command execution: gRPC, streaming/WebSockets, cron scheduling, middleware-set response headers, channel-specific input/output hooks, and raw `net/http` handlers on the app chain.

### Decision

All of the above are **intentionally deferred** out of v0.4:

| Deferred Feature | Rationale for Deferral | Current v0.4 Alternative |
| --- | --- | --- |
| **gRPC transport** | Would add heavy external dependencies (`google.golang.org/grpc`, `protobuf`) violating root zero-dependency design; requires designing durable `api.proto` field-number evolution. | Separate module post-v0.4 once core stabilizes. |
| **Streaming & WebSockets** | Command signatures are strictly unary `(I) -> (O, Result[L])`; streaming needs distinct lifecycle, backpressure, and OpenAPI/MCP semantics. | Compose custom handlers alongside `web.Handler(app)` on an outer `http.ServeMux`. |
| **Cron / background schedulers** | Crosses toward "padrone del teatro" lifecycle ownership (ADR-001) and duplicates mature OS/orchestrator schedulers. | Invoke CLI commands via cron/systemd/Kubernetes CronJob, or pass `cmd.Call` into an in-process worker. |
| **Middleware response headers** | Middleware intentionally does not observe or mutate command outputs, keeping the pipeline simple and channel-agnostic. | Use `web.Config.Middleware` for HTTP-wide headers (CORS, security headers, request IDs) or output struct tags for command-specific headers. |
| **Channel-specific input/output methods** | Adds per-channel coupling inside domain types before real-world patterns are proven. | Keep domain types transport-neutral; use output `Content-Type` tags for raw HTTP text/bytes (e.g., CSV export). |
| **Raw `net/http.Handler` chains on `App`** | Breaks transport-neutral signatures and OpenAPI/CLI/MCP parity on the core builder. | Wrap `web.Handler(app)` or mount custom handlers alongside it on an outer `http.ServeMux`, or use `web.Config.Middleware`. |

### Rationale & Alternatives

Shipping a cohesive, thoroughly tested, zero-dependency v0.4 core + HTTP/OpenAPI + CLI + MCP gives a rock-solid foundation before expanding surface area. Each deferred feature can be evaluated in its own ADR without breaking v0.4 contracts.
