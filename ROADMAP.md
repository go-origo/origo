# Origo Roadmap

Status of **`origo` v0.x**.

## Planned

### Todo

Ordered by implementation effort, quickest first.

- [x] **Devtools phase 1** ([#67](https://github.com/go-origo/origo/issues/67)) — Built-in `route:list`, `route:show`, `manifest:dump` (manifest v1), `about` and `env:check` (configuration stage only) shipped in every app, the `cmd/origo` forwarder, and `origo check` (analyzer, go vet, manifest checks with stable codes), which replaces the removed `origo-check`.
- [ ] **Devtools phase 2** ([#67](https://github.com/go-origo/origo/issues/67)) — `origo new` (a project laid out like `examples/todoapp`, `--with` channels, `go.mod` on the version of the `origo` binary, `--replace` for a checkout) on `internal/scaffold`, whose plans check every path before writing, never overwrite and support `--dry-run`. `origo make:command <pkg>.<Name>` writes a command with its parity test and prints its registration. `origo make:migration <name>` and `origo make:model <Name> [--migration] [--factory]` write into `database/migrations`, `models` and `database/factories` and print what to register. `origo dev` rebuilds and restarts the app on every change (fsnotify, or `--poll`), keeping the running one when a build fails; `cmd/origo` is now a nested module, released as `cmd/origo/vX.Y.Z`, so fsnotify stays out of the root `go.mod`. Phase 3 is done: `origo diff --against <manifest>` (`manifest.Diff`) reports breaking, unsupported and compatible changes by channel and binding; `event:list`, `schedule:list` and `schedule:run <job>` (through `cron.Trigger`, with the modules started) are built in; `openapi:dump` (`--ts` through `bunx`, `pnpm dlx` or `npx`) and `proto:dump` (the grpc channel's files through the sealed `channel.FileExporter`; a grpc release older than the root exports none) are built in; `origo check --deploy` runs the app's `deploy:check` (`APP_ENV`, `Module.Deploy`; the database warns on a URL without TLS). Phase 4 is done: `command:call <command> --json '{...}'` runs one command through the Call pipeline (`Info.CallJSON`), `origo model:show Post` describes a model from the source (`check.Models`), `make:event`, `make:middleware`, `make:job` and `make:module` generate code with its test, and `make:resource Post --channels=http` composes the database generators with CRUD commands tested on `dbtest`. Left for later, as the issue says: the local dashboard and tracing, `origo add`, `make:test` and `--register`. `hash` gains a `Deploy` once a root release ships the hook. `--with=db` needs a release that ships `database`, `database/postgres` and `database/migrate`.
- [ ] **Broadcasting phase 2** ([#44](https://github.com/go-origo/origo/issues/44)) — Official Redis Pub/Sub adapter, reconnect and resubscribe, namespace isolation and two-instance integration tests.
- [ ] **Broadcasting phase 3** ([#44](https://github.com/go-origo/origo/issues/44)) — PostgreSQL LISTEN/NOTIFY for live updates, after-commit dispatch and durable queued listeners with the database and queue modules.

### Needs design

- **Rate limiting**: Transport-agnostic middleware returning `CategoryLimited`, keyed by a resolver and backed by an in-memory stdlib token bucket. Likely ships as the memory driver of the `origo/cache` rate limiter instead of a separate core feature.
- **Validation labels and messages**: A `label:"..."` tag (and custom messages) for human-readable field names in errors, consistent with per-channel field remapping.
- **Per-connection WebSocket handle (`ws.Conn`)**: A handle to push messages to one connection, for per-connection state that topics ([#21](https://github.com/go-origo/origo/issues/21)) don't fit. To design: keeping domain packages free of `ws` (e.g. a transport-free interface injected via `ext`), and the lifecycle of goroutines that outlive the call (disconnect, shutdown, `Send` after close). Stream commands (`core.Stream[T]`) already cover a client following one feed for the length of a call; `ws.Conn` is only for pushes that outlive any call.
- **Clock in context**: A `Now(ctx)` clock with freeze/travel helpers in the testing package so `cron` schedules and time-dependent commands can be tested without waiting.

## Ecosystem Modules

Application-level packages inspired by Laravel (and its Go ports such as Goravel): same ideas, Go idioms. They need third-party libraries (drivers, `x/crypto`, River, cloud SDKs), so each one ships as a **nested Go module in this repo** (like `grpc/`), with its own `go.mod`. The root module stays zero-dependency.

### Shared conventions

- **Layout**: `github.com/go-origo/origo/<name>` with its own `go.mod`. Contracts, the in-memory driver, and the test fake live in the base module; heavy drivers live in nested driver modules (for example `cache/redis`) so an app only pulls the dependencies it uses.
- **No global facades**: Laravel's `Cache::get()` becomes an explicit value (`cache.Store`) registered with `Set` and reached through a typed resolver or `ctx`. Testable, no hidden state.
- **origo integration**: Each module exposes middleware, resolvers, and `OnBuild` checks where it fits, so it works the same on HTTP, CLI, MCP, WebSocket, gRPC, and `cron`. Fail-closed by default (missing config, unknown driver, or unauthenticated access fail at `Build()` or return a typed error).
- **Fakes for tests**: Every module ships a fake (`mail.Fake`, `queue.Fake`, ...) with assertions, ready for `origotest`.
- **Errors map to categories**: Driver errors map to `core` categories (`CategoryLimited`, `CategoryUnauthenticated`, `CategoryForbidden`, `CategoryNotFound`, ...).

### Modules

- **`origo/database`** ([#42](https://github.com/go-origo/origo/issues/42), widened to models and relationships): native over `database/sql`, no external ORM. **Shipped (milestone A0–A5)**: per-app pool module (`Module.Stop`/`Core.Close`), PostgreSQL driver as the nested `database/postgres` module (pgx), raw SQL, immutable table builder with composable predicates (`Where(db.Eq("published", true), db.GT("votes", 100))`), guarded writes, `db.Transaction` in `ctx` (savepoints, retry on confirmed 40001/40P01, `AfterCommit`, `Outside`, event delivery deferred to the commit), `model.Query[T]`/`Find`/`Create`/`Update` with startup or first-use descriptor checks, and `origo check` column diagnostics. **In the working tree (A6–A11, unreleased)**: `database/schema` DDL builder and the nested `database/migrate` module on Goose v3.30.2 (CLI-only `migrate`, `migrate:status`, `db:seed`, `migrate:fresh`) (A6); remaining CRUD, `Patch` with `core.Sometimes`, soft delete, hooks, upsert, `FirstOrCreate` (A7); eager loading with per-parent limits, `Has`/`WhereHas`, counts and pivots (A8); joins/grouping/unions, subqueries, scopes, offset/simple/cursor pagination, iterators (A9); seeders, `database/factory`, `database/dbtest` (A10); docs, CI with a PostgreSQL service, consumer examples as workspace tests (A11). **Next**: named connections; a consumer example in `examples/` once a release ships `database`; a root release that ships `database`, then a `go.mod` bump of `database/postgres` and `database/migrate` to it before their first `database/postgres/v*` and `database/migrate/v*` tags (`release.yml` verifies those tags standalone and documents the order; their `go.mod` require a pre-`database` root pseudo-version until then); a reporting channel for migration failures beyond the slog log. Open: whether a reporting API other than `Config.AfterCommitError` is needed, and the timing change of `Dispatch` inside transactions (coordinate with [#44](https://github.com/go-origo/origo/issues/44)). Optional per-command transaction middleware stays out until requested.
- **`origo/queue`**: Background jobs as a River wrapper (Postgres). A job is an origo command: `queue.Dispatch(ctx, cmd, in)` reuses the same typed input, validation, and middleware. Enqueue joins the `origo/database` tx (River `InsertTx`), so jobs never run for rolled-back data. Delays, retries with backoff, unique jobs, priorities, and queues; workers run under `Exec` with coordinated shutdown, like `cron`. Open question: a driver interface for non-Postgres backends (Redis, SQS) or River only.
- **`origo/mail`**: Mailable types (typed data + `html/template`/`text/template` views), Markdown mail, attachments. Drivers: SMTP (stdlib), SES, Postmark, Resend, log, plus `mail.Fake`. `mail.Queue(...)` sends via `origo/queue` after commit.
- **`origo/cache`** (with rate limiter): `cache.Store` with `Get`/`Put`/`Remember`/`Forget`/`Increment`, TTLs, typed generic helpers, and atomic locks. Drivers: memory, Redis, database. Rate limiter built on the store (fixed/sliding window and token bucket, Laravel `RateLimiter::for`-style named limiters), exposed as transport-agnostic middleware returning `CategoryLimited` and per-channel retry hints (`Retry-After` on HTTP). Supersedes the in-memory *Rate limiting* item above for multi-instance deployments.
- **`origo/auth`**: Authentication and authorization.
  - *Authn*: guards (session, opaque API token like Sanctum, JWT), a `UserProvider` interface, `auth.User[U](ctx)` typed resolver, login throttling via `origo/cache`.
  - *Authz*: gates and policies (`Allow(ctx, "update", post)`), policy registration checked at `Build()`, failures map to `CategoryForbidden`.
  - *Sub-packages*: `auth/social` (OAuth2/OIDC login like Socialite: Google, GitHub, Apple, Microsoft), `auth/passkeys` (WebAuthn registration/login), `auth/twofactor` (TOTP, recovery codes, confirm flow like Fortify).
- **`origo/session`**: Sessions with drivers (encrypted cookie, database, Redis, memory), flash data, ID regeneration on login, CSRF tokens, and idle/absolute expiry. Session-backed on HTTP and WebSocket handshake; ignored or token-based on CLI/MCP/gRPC.
- **`origo/drive`**: Filesystem abstraction like Laravel Storage: `Put`/`Get`/streams/`Delete`/`List`, visibility, temporary signed URLs. Drivers: local, S3-compatible (S3, R2, MinIO), GCS, plus a fake. Integrates with `web` uploads.
- **`origo/hash`**: Worth having, kept small: password hashing with argon2id (default) and bcrypt, `NeedsRehash`, and an `Encrypter` (AES-256-GCM, key rotation) used by `session` cookies and signed URLs. Needed by `auth` and `session`, so it comes first. Shipped as `origo/hash` (stacked on the module system); the `crypto` rename stays open until `session` uses the encrypter.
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

1. **Compile-time channel gating**: Apps are created through `origo.New` or `origo.Run`, and channels are configured through `origo.Config`. Binding a command to a channel the config leaves out fails at `Build()`, not at compile time. Revisit only if Go's type system makes compile-time gating worth the extra boilerplate.
2. **Upstream Go 1.27 `Result[L]` issue tracking**: Submit the standalone reproducer in [`docs/reproducers/go127-result-identity`](docs/reproducers/go127-result-identity/README.md) upstream and verify across subsequent Go toolchain releases before removing the `out, err := ...` guard.
3. **Devtools metadata** ([#67](https://github.com/go-origo/origo/issues/67)): `route:show` shows bindings, inputs, errors and outputs per channel, but not middleware and resolvers, which need a hook that names them consistently. `about` cannot name the database driver: the root package must not import `database`, so modules need a way to describe themselves. `Info.Func` identifies a command for display and lookup only; `diff` should compare bindings by channel and address. `env:check` cannot see the values a module rejects only in `Start` (such as `DATABASE_MAX_CONNECTIONS=0`): a side-effect-free validation hook on `Module` would let it report them.
