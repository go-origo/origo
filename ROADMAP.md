# Origo Roadmap

Status of **`origo` v0.x**.

## Planned

### Todo

Ordered by implementation effort, quickest first.

- **Command listing**: A built-in `<app> commands [--json]` listing every command and its per-channel bindings from `core.Built`.
- **Per-command body limit**: Override `web.Config.MaxBodyBytes` for a single command. Decide first how a chain carries transport-specific settings without `core` importing `web`.
- **Testing package (`origotest`)**: A client that runs the same command through `Call`, HTTP (`httptest`), CLI, and MCP with concise assertions (status, JSON path, `ErrorIs[T]`, category) so apps can verify cross-channel parity. Ecosystem module fakes build on it. Since `origo.Run` is the only public way to create an app, it builds the app from the same `origo.Options` (`origotest.New(t, bootstrap.Options())`) and overrides only what a test needs, such as CLI streams.
- **Presence-aware input (`core.Opt[T]`)**: Distinguishes an absent field from a zero value (for PATCH-style updates), emitted as a non-required schema property. Touches decoding on every channel.
- **Streaming commands**: A `core.Stream[T]` command shape for gRPC server streaming, WebSocket server push, and MCP SSE response streams.

### Needs design

- **Rate limiting**: Transport-agnostic middleware returning `CategoryLimited`, keyed by a resolver and backed by an in-memory stdlib token bucket. Likely ships as the memory driver of the `origo/cache` rate limiter instead of a separate core feature.
- **Validation labels and messages**: A `label:"..."` tag (and custom messages) for human-readable field names in errors, consistent with per-channel field remapping.
- **Per-connection WebSocket handle (`ws.Conn`)**: A handle to push messages to one connection, for per-connection state that topics ([#21](https://github.com/go-origo/origo/issues/21)) don't fit. To design: keeping domain packages free of `ws` (e.g. a transport-free interface injected via `ext`), the lifecycle of goroutines that outlive the call (disconnect, shutdown, `Send` after close), and overlap with **Streaming commands**.
- **Clock in context**: A `Now(ctx)` clock with freeze/travel helpers in the testing package so `cron` schedules and time-dependent commands can be tested without waiting.

## Ecosystem Modules

Application-level packages inspired by Laravel (and its Go ports such as Goravel): same ideas, Go idioms. They need third-party libraries (drivers, `x/crypto`, River, cloud SDKs), so each one ships as a **nested Go module in this repo** (like `grpc/`), with its own `go.mod`. The root module stays zero-dependency.

### Shared conventions

- **Layout**: `github.com/go-origo/origo/<name>` with its own `go.mod`. Contracts, the in-memory driver, and the test fake live in the base module; heavy drivers live in nested driver modules (for example `cache/redis`) so an app only pulls the dependencies it uses.
- **No global facades**: Laravel's `Cache::get()` becomes an explicit value (`cache.Store`) registered with `Set` and reached through a typed resolver or `ctx`. Testable, no hidden state.
- **origo integration**: Each module exposes middleware, resolvers, and `OnBuild` checks where it fits, so it works the same on HTTP, CLI, MCP, WebSocket, gRPC, and `cron`. Fail-closed by default (missing config, unknown driver, or unauthenticated access fail at `Build()` or return a typed error).
- **Fakes for tests**: Every module ships a fake (`mail.Fake`, `queue.Fake`, ...) with assertions, ready for `origotest`.
- **Errors map to categories**: Driver errors map to `core` categories (`CategoryLimited`, `CategoryUnauthorized`, `CategoryForbidden`, `CategoryNotFound`, ...).

### Modules

- **`origo/database`**: `database/sql` (and `pgx`) wrapper with Laravel-style transactions: `db.Transaction(ctx, func(ctx) error)` carries the tx in `ctx` so nested commands and `Call` join it automatically, nested calls become savepoints, retry on deadlock/serialization failure, and `AfterCommit` hooks (used by queues, mail, and notifications so jobs only dispatch after commit). Optional per-command transaction middleware. Migrations and seeders: open question (build our own vs wrap goose/atlas). No ORM in scope.
- **`origo/queue`**: Background jobs as a River wrapper (Postgres). A job is an origo command: `queue.Dispatch(ctx, cmd, in)` reuses the same typed input, validation, and middleware. Enqueue joins the `origo/database` tx (River `InsertTx`), so jobs never run for rolled-back data. Delays, retries with backoff, unique jobs, priorities, and queues; workers run under `Exec` with coordinated shutdown, like `cron`. Open question: a driver interface for non-Postgres backends (Redis, SQS) or River only.
- **`origo/mail`**: Mailable types (typed data + `html/template`/`text/template` views), Markdown mail, attachments. Drivers: SMTP (stdlib), SES, Postmark, Resend, log, plus `mail.Fake`. `mail.Queue(...)` sends via `origo/queue` after commit.
- **`origo/cache`** (with rate limiter): `cache.Store` with `Get`/`Put`/`Remember`/`Forget`/`Increment`, TTLs, typed generic helpers, and atomic locks. Drivers: memory, Redis, database. Rate limiter built on the store (fixed/sliding window and token bucket, Laravel `RateLimiter::for`-style named limiters), exposed as transport-agnostic middleware returning `CategoryLimited` and per-channel retry hints (`Retry-After` on HTTP). Supersedes the in-memory *Rate limiting* item above for multi-instance deployments.
- **`origo/auth`**: Authentication and authorization.
  - *Authn*: guards (session, opaque API token like Sanctum, JWT), a `UserProvider` interface, `auth.User[U](ctx)` typed resolver, login throttling via `origo/cache`.
  - *Authz*: gates and policies (`Allow(ctx, "update", post)`), policy registration checked at `Build()`, failures map to `CategoryForbidden`.
  - *Sub-packages*: `auth/social` (OAuth2/OIDC login like Socialite: Google, GitHub, Apple, Microsoft), `auth/passkeys` (WebAuthn registration/login), `auth/twofactor` (TOTP, recovery codes, confirm flow like Fortify).
- **`origo/session`**: Sessions with drivers (encrypted cookie, database, Redis, memory), flash data, ID regeneration on login, CSRF tokens, and idle/absolute expiry. Session-backed on HTTP and WebSocket handshake; ignored or token-based on CLI/MCP/gRPC.
- **`origo/drive`**: Filesystem abstraction like Laravel Storage: `Put`/`Get`/streams/`Delete`/`List`, visibility, temporary signed URLs. Drivers: local, S3-compatible (S3, R2, MinIO), GCS, plus a fake. Integrates with `web` uploads.
- **`origo/hash`**: Worth having, kept small: password hashing with argon2id (default) and bcrypt, `NeedsRehash`, and an `Encrypter` (AES-256-GCM, key rotation) used by `session` cookies and signed URLs. Needed by `auth` and `session`, so it comes first. Open question: name it `origo/crypto` since it holds both.
- **`origo/notifications`**: Later phase. One notification, many channels (mail, database, Slack, SMS, web push), `Notifiable` interface, queued delivery via `origo/queue`. Depends on mail, queue, and database, so it waits for those.
- **`origo/utils`**: Needs design. Generic helpers inspired by Laravel `Str`/`Arr`/Collections and `Pipeline`. Go style discourages a `utils` grab-bag, so prefer focused packages (`str`, `collect`, `pipeline`) and add only helpers the other modules actually need. Likely zero-dependency.

### Suggested order

Start after `origotest`, so every module's fake targets it from day one. `hash` goes first because it is small and also sets up the nested-module layout, `Justfile`, and CI that later modules reuse.

1. `hash` → `cache` (memory driver + rate limiter) → `database`
2. `session` → `mail` (SMTP + fake)
3. `queue` (needs `database`) → `drive`
4. `auth` (core guards + gates/policies)
5. `auth/social`, `auth/passkeys`, `auth/twofactor`
6. `notifications`, `utils` (as needs appear)

## Open Architectural Questions

1. **Compile-time channel gating**: Apps are created only by `origo.Run`, and channels are configured only through `origo.Config`. Binding a command to a channel the config leaves out fails at `Build()`, not at compile time. Revisit only if Go's type system makes compile-time gating worth the extra boilerplate.
2. **Upstream Go 1.27 `Result[L]` issue tracking**: Submit the standalone reproducer in [`docs/reproducers/go127-result-identity`](docs/reproducers/go127-result-identity/README.md) upstream and verify across subsequent Go toolchain releases before removing the `out, err := ...` guard.
