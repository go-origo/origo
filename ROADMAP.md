# Origo Roadmap

Status of **`origo` v0.x**.

## Planned

### Todo
- **Testing package** (`origotest`): a client that runs the same command through `Call`, HTTP (`httptest`), CLI, and MCP, with a small set of assertions (status, JSON path, `ErrorIs[T]`, category), so apps can verify cross-channel parity.
- **Per-command timeout**: `.Timeout(d)` on a chain that cancels the command context and returns `CategoryTimeout` on every channel.
- **Presence-aware input** (`core.Opt[T]`): tells an absent field apart from a zero value (for PATCH-style updates), generated as a non-required schema property.
- **Per-command body limit**: override `web.Config.MaxBodyBytes` for one command.
- **Command listing**: a built-in `<app> commands [--json]` that lists every command and its per-channel binding (HTTP route, CLI name, MCP tool, cron schedule) from `core.Built`.
- **More validation rules**: `ulid`, `base64`, `json`, `mac`, `timezone`, `multipleof`, `digits`, and date bounds (`before`/`after`), compiled at build time like the existing rules.
- **Streaming commands** (a `core.Stream[T]` command shape for gRPC server streaming, WebSocket server push, and MCP SSE response streams)
- Redo design of the website
- Move the docs in another repo
- Rename orgs and repos to `gowuwu` and `origo` (and update the Go module path)
### Needs design
- **Rate limiting**: transport-agnostic middleware returning `CategoryLimited`, keyed by a resolver, backed by an in-memory stdlib token bucket. Decide whether it ships in `core` or as an example extension.
- **Validation labels and messages**: a `label:"..."` tag (and custom messages) for human-readable field names in errors, consistent with per-channel field name remapping.
- **Clock in context**: a `Now(ctx)` clock with freeze/travel helpers in the testing package, so `cron` schedules and time-dependent commands can be tested without waiting.

## Open Architectural Questions

1. **Typed channels on `App` vs `core.New(...)`**: Today channels pass into `core.New(app, channels...)` ([ADR-003](docs/ARCHITECTURE_DECISIONS.md#adr-003-channel-registration-via-new--sealed-channel-interface)). Revisit only if Go's type system or production usage makes compile-time channel gating worth the extra boilerplate and loss of runtime channel flexibility.
2. **Upstream Go 1.27 `Result[L]` issue tracking**: Submit the standalone reproducer in [`docs/reproducers/go127-result-identity`](docs/reproducers/go127-result-identity/README.md) upstream and verify across subsequent Go toolchain releases before removing the `out, err := ...` guard ([ADR-008](docs/ARCHITECTURE_DECISIONS.md#adr-008-go-127-resultl-interface-conversion-workaround)).
