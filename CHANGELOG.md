# Changelog

What users of origo notice in each release, all modules together. The notes of a release on GitHub are its section here.

## Unreleased

### WebSocket

- Connections on the same server share one broker subscription per topic and key. The server encodes each broadcast once and compresses it once when needed.

### Changed behavior

- **SQLite file databases in WAL mode** now default to `synchronous=NORMAL`. A power loss or system crash can undo recent commits. Pass `?synchronous=full` to `fsync` on every commit.
- **`Hit` and `Throttle` on the memory store fail on a canceled ctx**, returning its error without counting as on Redis. `cache.NewMemoryStore(now)` also counts limits on `now`.

### Cache and sessions

- **Limits are faster in the memory store.** `Throttle` and `Hit` count a call in one step without retrying, fixing stalls at very high rates.

### `origo` command

- **New apps keep more database connections open.** `origo new` sets `DATABASE_MAX_IDLE_CONNECTIONS=10` in `.env`, so an app reconnects less between bursts of concurrent queries. The default of 2 stays, and existing apps do not change: [add the line](database/README.md#keep-more-connections-open) to opt in.

### Mail and files

- `drive.Move` on a local disk renames the file on Linux, macOS and other Unix systems (it still copies and deletes symlinks, files with several hard links, cross-device moves, and every file on Windows; `LocalStore` still derives `ContentType` from the destination path extension and content), and `drive.Move` and `drive.Copy` on a memory disk share the file's immutable data while preserving stored `ContentType`, avoiding reading or copying large files.

### Fixes

- `drive.Move` on a local disk no longer deletes a file whose old and new paths are the same file, as through a linked directory or when only the case of a name changes on Windows or macOS.

## v0.6.0 - 2026-12-30

### Breaking changes

- `Routes` of `origo.Options` is now `Register`: rename `Routes: routes.Register` to `Register: routes.Register`. It receives the whole app, so events and queued and scheduled jobs go there too.
- `origo make:migration` is the only generator left. `make:command`, `make:job`, `make:model`, `make:event`, `make:middleware`, `make:module`, `make:resource` and `make:test` are gone: write that code by hand, where your app keeps it. The [blog example](examples/blogapp) has a model with its commands and test to copy.
- `origo add` is gone. To add a feature or a driver to an app, run `go get`, import it in `bootstrap` and set its variables, as [its guide](https://go-origo.github.io/website/docs/how-to/add-a-module) shows. The [Docker guide](https://go-origo.github.io/website/docs/how-to/docker) has the Dockerfile. `origo new --with=...` takes the same features as before.
- The event of a listener that runs as a job is now an option of `QUEUE`: `a.ON(orders.Paid).QUEUE("orders.invoice", opts...).Command(f)` becomes `a.QUEUE("orders.invoice", queue.When(orders.Paid), opts...).Command(f)`. The job runs as before. For a job with two events, write `queue.When` twice. `ON` with `QUEUE` in one chain fails at startup, also when `ON` is on a branch above, and the error shows what to write.

### Changed behavior

- **Jobs run in the tests of new apps.** `tests.New` of an app made by `origo new` sets `QUEUE_DRIVER=sync`, so a job runs as soon as it is dispatched. It ignores delays and does not retry: test those with `queuetest.Isolate` or `QUEUE_DRIVER=database`. Existing apps keep their `tests/tests.go`.

- **MCP speaks the current version of the protocol**, `2026-07-28`, next to `2025-03-26`, `2025-06-18` and `2025-11-25`. The client picks the version and apps change nothing. `RequireInitialize` holds for the older versions only, because the new one has no `initialize`: `deploy:check` no longer asks for it.

### `ai`

- **Saved conversations.** `agent.Prompt(in.Message).Conversation(in.ConversationID, in.User).Run(ctx)` keeps a chat in the app's database: an empty ID starts one, and `res.ConversationID` goes on with it. The model gets the last 100 messages, or those of `MaxConversationMessages`. The ID of someone else's chat answers 404; a command that declares `core.Err[ai.ConversationNotFound]` has it in its OpenAPI document too. Add `ai.CreateTables` to the migrations. `ai.Conversations(user)` lists, reads and deletes the chats of a user, and `ai.PruneConversations` deletes old ones. A stream of a saved chat starts with a `stream_start` event that has the ID.

### `origo` command

- **A template repository.** [go-origo/starter](https://github.com/go-origo/starter) is the app that `origo new` creates, published again at each release: click **Use this template** on GitHub to start from it.

### Fixes

- `origo new --with=sqlite,queue` works on SQLite. It still asked for PostgreSQL, which the queue has not needed since v0.5.0.
- `origo new --with=...` always writes `.env`. Some sets of features, such as `cli,queue`, had none.

## v0.5.0 - 2026-12-29

### Breaking changes

- `origo.Config` has one list of channels. `HTTP: &web.Config{...}` becomes `Channels: []core.Channel{web.New(web.Config{...})}`, and so do `CLI`, `MCP`, `WS` and `Cron`. `Configure` reaches their settings with `origo.Section[web.Config](cfg)`.
- `Config.App` is gone: write `Name`, `Version` and `Description` directly. The fields of `Config` also go directly in `origo.Options`.
- `Cron`, `Queue` and `On` are now `CRON`, `QUEUE` and `ON`. `WithCron` and `WithQueue` are `WithCRON` and `WithQUEUE`.
- `QUEUE` and `GRPC` come from their modules. Embed `queue.Queue[App]` instead of `queue.Console[App]`, and `grpc.Services[App]` instead of `grpc.GRPCOptions[App]`. `core.QueueOption` is `queue.JobOption`, and `queue.Register` is gone.

### Changed behavior

These compile as before, but an existing app may act differently.

- **Mail is really sent.** `MAIL_URL` alone chooses the mailer. An app with `MAIL_URL` and no `MAIL_DRIVER` used to log its mail. Set `MAIL_DRIVER=log` to keep logging.
- **CORS is on** for the paths under `/api/`: every origin, no credentials. `DisableCORS` in `web.Config` turns it off.
- **`PORT` is read.** Without `HTTP_ADDR`, a `PORT` in the process environment replaces the port of `web.Config.Addr`, and `HTTP_HOST` its host.
- **OpenAPI names.** A route without its own `Tags` and `OperationID` gets them from its function, such as `orders.List`. Generated clients may change.
- **Queue without a database.** `Dispatch` used to fail. Now the job runs at once, with a warning. `QUEUE_DRIVER=database` makes such an app fail at startup.
- **HTML mail gets a text body**, made from the HTML when the message has none.
- **`drive.ServeHandler`** answers a bad or expired signature with 404 instead of 403, and an upload of the wrong type with 403 instead of 415. HTML, SVG and XML are always attachments, and dot files are never served.
- **`migrate`, `db:seed` and `migrate:fresh`** read `APP_ENV` when `Options.Environment` is empty.
- **`origo new`** makes a complete app. Pass `--minimal` for the small one.

### New modules

| Module | What it does |
| --- | --- |
| [`auth`](auth) | Logins, access tokens with scopes, two-factor authentication, password resets, email verification, password confirmation and policies. `auth/social` adds Google, GitHub and Microsoft |
| [`auth/passkeys`](auth/passkeys) | Logins with a fingerprint, a face or a security key |
| [`billing`](billing) | Subscriptions and payments with Stripe, and a fake provider for development |
| [`ai`](ai) | Prompts, agents and tools on Claude, Gemini, OpenAI, OpenCode and compatible servers |
| [`notification`](notification) | One notification over mail, an inbox, Slack, webhooks and broadcasts |
| [`webhook`](webhook) | Signed webhooks for the customers of an app, with retries |
| [`sms`](sms) | Text messages with Telnyx and Twilio |
| [`feature`](feature) | Feature flags that keep each user's answer and can be paused for everyone |
| [`database/search`](database/search) | Model search on the database or Meilisearch |
| [`image`](image) | Resizes and converts uploads |
| [`httpclient`](httpclient) | Requests to other APIs with timeouts, retries and a fake |
| [`log`](log) | Channels, levels and request context for `log/slog` |
| [`tracing`](tracing) | OpenTelemetry traces of requests, commands and SQL statements |
| [`sentry`](sentry) | Sends unexpected errors to Sentry |
| [`queue/redis`](queue/redis) | Background jobs on Redis |

### `origo` command

- `origo new` sets up accounts, a database, sessions, cache, mail and files, then installs the modules. `--with=sqlite` needs no database server, and `--no-install` runs nothing.
- `origo add` installs features and drivers and writes their wiring, such as `origo add mail/resend session/redis`. It prints what it could not edit.
- `origo add docker` writes a Dockerfile: static, without a shell and not run as root.
- `origo client:ts` writes a typed TypeScript client of the HTTP commands. `--check` fails when the file is out of date, and `origo dev --client` rewrites it after each build.
- `origo dev --migrate` runs pending migrations before each start.
- New apps with a database have `tests.New(t)`, which starts the app with its own database and migrations for a test.
- `make:command` and `make:resource` say who may call a command in an app with `auth`.

### Core and app

- Unexpected errors and panics of every channel go through one path: the log, then `Config.Errors.Report`. `origo.Report` sends an error that the app handles, and `Config.Errors.Ignore` drops one. Tests can check them with `Reported` and `NothingReported`.
- `APP_URL` and `APP_FRONTEND_URL` are the public addresses. `origo.URL` and `origo.FrontendURL` build links from them, never from the `Host` header.
- `core.Redirect` is a command output that redirects on HTTP and returns the URL elsewhere.
- `core.ClientAddr` and `core.ClientNetwork` give the caller's address on HTTP, WebSocket, MCP and gRPC.
- Importing a driver package adds it to its module, so `.env` only selects one. An unknown driver names the missing import.
- Modules can bind commands, serve HTTP paths, set the logger and receive errors: `Module.Setup`, `Mounts`, `Logger`, `Report`, `Defaults` and `Uses`.
- `deploy:check` shows what each module uses, such as the mail driver, and warns about unsafe addresses, CORS credentials for every origin and a missing health check.
- `Env.Global` reads a variable without the prefix of the app, such as `AWS_ACCESS_KEY_ID`.

### HTTP and WebSocket

- `web.Config.Health` (`HTTP_HEALTH`) answers health checks. New apps use `/up`.
- `web.Config.CORS` has the settings of Laravel for Go.
- `HTTP_DOCS=false` turns off the API documentation.
- WebSocket connections close when their session ends. `ws.Config.ConnectionKeys` and `ws.CloseConnections` do the same for keys of the app, on every instance.

### Queue and cron

- `QUEUE_DRIVER` selects `database`, on PostgreSQL or now SQLite, `sync`, `discard`, or `redis` from the new module.
- `queue.Driver` and `queue.Store` keep jobs somewhere else, and `queuetest.Run` tests a store.
- The queue gives up at once on an error whose `Permanent()` is true, and waits out a `RetryAfter()` without using up an attempt.
- The error that ends a job is reported. An attempt that runs again only logs a warning.
- `cron.OnOneRunner` and `cron.WithoutOverlapping` work over all copies of an app, with locks in `cache`. `schedule:list` marks locked jobs and `schedule:clear-cache` releases them.

### Database

- `hash.Encrypted` is a model column that is encrypted in the database. It is redacted in logs and refused in outputs.
- Each statement is a debug line in the log, and `Config.QueryListener` receives it, failed ones included. Neither gets the bound values.
- A failed migration prints the error of the database.
- `migrate:fresh` needs no `FreshSchema` on SQLite.

### Cache and sessions

- `CACHE_STORES` names more stores, which `cache.Use(name)` selects.
- `CACHE_DRIVER=failover` tries several stores in order, and `discard` keeps nothing.
- `cache/database` works on SQLite, uses the table `cache` by default and deletes expired rows by itself.
- `cachetest.Isolate` gives an app memory stores that a test can make fail.
- `session.DestroyOtherSessions` and `session.DestroyUserSessions` end the sessions of a user.

### Mail and files

- Messages have views, with the layout and components of Laravel for Go.
- A message with `ShouldQueue` is sent in the background, without wiring. `Pending.Delay` puts it off and `SendNow` skips the queue.
- `mail/postmark` is a new driver.
- Every message has an ID that its retries keep. Resend gets it as the idempotency key. `mail.Error` says whether a retry can help.
- `drive` serves the files of memory and local disks without a route, with ranges and signed downloads and uploads.
- `drive/s3` works with any S3-compatible service from its endpoint, bucket and keys, and reads the `AWS_*` variables from `.env` too.
- `drive.WithInlineFilename` names a file that the browser shows.

### Fixes

Bugs that v0.4.0 had. Fixes to code that is new in this release are not listed.

- `cache.Remember` in a transaction no longer waits for another call to load the key, and `RememberStale` refreshes outside the caller's transaction and only once.
- `cache/database` accepts keys that PostgreSQL refuses.
- `mail` does not deliver twice after a lost SMTP `QUIT`, and keeps addresses out of errors.
- `drive/s3` accepts download names with accents or quotes, and says why a request failed.
- `drive` uses `storage/app/private` for a local disk without `DRIVE_ROOT`.
- `middleware.Logger` logs a request whose handler panics.
- Errors of MCP resources and prompts are reported.
- Fields with `json:",string"` are described and read as strings.
- `database/sqlite` names the missing directory of a database file.

**All changes:** [v0.4.0...v0.5.0](https://github.com/go-origo/origo/compare/v0.4.0...v0.5.0)

## Earlier releases

See the [releases on GitHub](https://github.com/go-origo/origo/releases).
