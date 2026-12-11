# Origo Roadmap

Status of **`origo` v0.x**.

## Planned

### Todo

- **Testing package (`origotest`)**: A client that runs the same command through `Call`, HTTP (`httptest`), CLI, and MCP with concise assertions (status, JSON path, `ErrorIs[T]`, category) so apps can verify cross-channel parity.
- **Per-command timeout**: `.Timeout(d)` on a chain that cancels the command context and returns `CategoryTimeout` on every channel.
- **Presence-aware input (`core.Opt[T]`)**: Distinguishes an absent field from a zero value (for PATCH-style updates), emitted as a non-required schema property.
- **Per-command body limit**: Override `web.Config.MaxBodyBytes` for a single command.
- **Command listing**: A built-in `<app> commands [--json]` listing every command and its per-channel bindings from `core.Built`.
- **More validation rules**: `ulid`, `base64`, `json`, `mac`, `timezone`, `multipleof`, `digits`, and date bounds (`before`/`after`), compiled at build time.
- **Streaming commands**: A `core.Stream[T]` command shape for gRPC server streaming, WebSocket server push, and MCP SSE response streams.

### Needs design

- **Rate limiting**: Transport-agnostic middleware returning `CategoryLimited`, keyed by a resolver and backed by an in-memory stdlib token bucket.
- **Validation labels and messages**: A `label:"..."` tag (and custom messages) for human-readable field names in errors, consistent with per-channel field remapping.
- **Per-connection WebSocket handle (`ws.Conn`)**: A handle to push messages to one connection, for per-connection state that topics ([#21](https://github.com/go-origo/origo/issues/21)) don't fit. To design: keeping domain packages free of `ws` (e.g. a transport-free interface injected via `ext`), the lifecycle of goroutines that outlive the call (disconnect, shutdown, `Send` after close), and overlap with **Streaming commands**.
- **Clock in context**: A `Now(ctx)` clock with freeze/travel helpers in the testing package so `cron` schedules and time-dependent commands can be tested without waiting.

## Open Architectural Questions

1. **Typed channels on `App` vs `core.New(...)`**: Today channels pass into `core.New(app, channels...)`. Revisit only if Go's type system or production usage makes compile-time channel gating worth the extra boilerplate and loss of runtime channel flexibility.
2. **Upstream Go 1.27 `Result[L]` issue tracking**: Submit the standalone reproducer in [`docs/reproducers/go127-result-identity`](docs/reproducers/go127-result-identity/README.md) upstream and verify across subsequent Go toolchain releases before removing the `out, err := ...` guard.
