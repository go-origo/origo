<p align="center">
  <img src="docs/logo.svg" alt="Origo gopher" width="112" height="112">
</p>

<h1 align="center">Origo</h1>

<p align="center"><strong>One origin. Every transport.</strong><br>Write a typed Go command once and run it over HTTP, CLI, MCP, WebSocket, gRPC, Cron, or direct Go calls.</p>

<p align="center">
  <a href="https://github.com/go-origo/origo/actions/workflows/ci.yml"><img src="https://img.shields.io/github/actions/workflow/status/go-origo/origo/ci.yml?branch=main&amp;label=CI&amp;logo=githubactions&amp;logoColor=white" alt="CI"></a>
  <a href="https://github.com/go-origo/origo/releases"><img src="https://img.shields.io/github/v/release/go-origo/origo?include_prereleases&amp;label=release&amp;color=69D7E4" alt="Release"></a>
  <a href="go.mod"><img src="https://img.shields.io/badge/Go-1.27%2B-00ADD8?logo=go&amp;logoColor=white" alt="Go 1.27+"></a>
  <a href="https://pkg.go.dev/github.com/go-origo/origo"><img src="https://img.shields.io/badge/pkg.go.dev-reference-00ADD8?logo=go&amp;logoColor=white" alt="Go Reference"></a>
  <br>
  <a href="go.mod"><img src="https://img.shields.io/badge/dependencies-0%20external-69D7E4" alt="Zero external dependencies"></a>
  <a href="https://go-origo.github.io/website/docs"><img src="https://img.shields.io/badge/docs-online-69D7E4?logo=readthedocs&amp;logoColor=white" alt="Documentation"></a>
  <a href="https://github.com/go-origo/origo/stargazers"><img src="https://img.shields.io/github/stars/go-origo/origo?logo=github" alt="GitHub stars"></a>
  <a href="LICENSE"><img src="https://img.shields.io/github/license/go-origo/origo?color=blue" alt="MIT license"></a>
</p>

<p align="center">
  <a href="#features">Features</a> ·
  <a href="#installation">Installation</a> ·
  <a href="#quickstart">Quickstart</a> ·
  <a href="#how-it-works">How it works</a> ·
  <a href="#benchmarks">Benchmarks</a> ·
  <a href="https://go-origo.github.io/website/docs">Docs</a>
</p>

Origo takes its name from the Latin *origo*, meaning "origin" or "source". A command is a Go function with typed input and output and a `core.Result[...]` return value that declares its public errors.

## Features

- **Zero external runtime dependencies.** The root module uses only the Go 1.27 standard library (`encoding/json/v2`, `net/http`, `errors.AsType`, `reflect.TypeFor`).
- **Compile once at `Build()`.** Origo inspects struct tags at startup to compile input binding, validation trees, resolver graphs, OpenAPI 3.1.0 documents, and MCP tool schemas ahead of requests.
- **Seven transports, one handler.** Bind a single Go function to HTTP, CLI, MCP, WebSocket, gRPC, cron, and direct typed Go `Call`.
- **Fail-closed defaults.** Unknown JSON keys fail decoding, `ext:"..."` fields come only from resolvers, undeclared errors map to `500`, and extensions enforce startup rules with `OnBuild`.
- **50 built-in validation rules.** Recursive struct, slice, array, and pointer checks with custom `Rule[T]`, `InTransform`, and cross-field `Validate` hooks.
- **Typed error categories.** Declare expected failures with `core.Err`..`core.Err8`; Origo maps them to HTTP status codes, RFC 9457 `application/problem+json`, gRPC status codes, and `core.ExitCode`.
- **Composable extensions.** Embed `core.Core[App]` and `core.Ext[S]` to add chainable branch methods, cross-channel or per-channel middleware, `Before` hooks, `Decorate` singletons, and `Lazy[T]` resources.
- **Stream commands.** `Stream` binds `func(ctx, in, *core.Stream[T]) core.Result[L]` to gRPC server streaming, WebSocket item frames, HTTP Server-Sent Events, CLI NDJSON, aggregated MCP results, and a typed `iter.Seq2` from `Call`.
- **[Database and models](database/README.md).** Use raw SQL, immutable queries and typed models in one transaction. The PostgreSQL and SQLite drivers and Goose migrations are separate modules.
- **[Sessions](https://pkg.go.dev/github.com/go-origo/origo/session).** Import `origo/session` and call `session.Put(ctx, "theme", "dark")`: cookie sessions on HTTP, readable over WebSocket, with memory, file, encrypted-cookie, database and Redis drivers chosen in `.env`. It is a separate module.
- **[Background jobs](https://pkg.go.dev/github.com/go-origo/origo/queue).** Bind a command with `a.Queue("emails.welcome")` and dispatch it with `queue.Job[Input]("emails.welcome").Dispatch(ctx, in)`: the job joins the database transaction, and workers run it with the same validation and middleware, with retries, delays, priorities, unique and debounced jobs, chains and batches. `a.On(orders.Paid).Queue("orders.invoice")` makes an event listener durable. It runs on River and PostgreSQL, in a separate module.
- **[Authentication and policies](https://pkg.go.dev/github.com/go-origo/origo/auth).** Embed `auth.Auth[App, models.User]` in the app and take the user as an input: `User models.User` with `ext:"auth"` needs a login, `*models.User` also lets guests in. The app does not start when a command that clients reach says nothing about who may call it. `auth.Attempt(ctx, email, password, remember)` logs in with the session, `auth.Via(fn)` authenticates requests with your own function, such as for API tokens, `auth.SendPasswordReset` and `auth.ResetPassword` handle a forgotten password, and policies are plain functions. It is a separate module.
- **Inspection commands.** Every app answers `route:list`, `route:show`, `manifest:dump`, `about` and `env:check`, even without a CLI channel; the [`origo`](cmd/origo) command builds the app and runs them: `origo route:list --channel=mcp`, or `origo route:show todos.Create` for a command's inputs, errors and the middleware, Before hooks and resolvers around it on each channel.
- **Built-in static analyzer.** `origo check` catches unregistered exported commands, unclosed chains, discarded `.Branch()` results and misspelled model columns, runs `go vet`, and with `--app` flags MCP tools without a description. Each finding has a stable code; `--json`, `--strict` and `--tag` fit CI. It replaces the former `origo-check` command.

## Installation

Requires Go 1.27 or later. Start with the `origo` command, which creates apps, runs them while you edit them, generates code and checks it:

```sh
go install github.com/go-origo/origo/cmd/origo@latest
```

`origo new` writes a `go.mod` that requires the framework. To add it to an existing module instead:

```sh
go get github.com/go-origo/origo

# Unary gRPC channel (separate module so grpc-go stays out of the root go.mod)
go get github.com/go-origo/origo/grpc
```

## Quickstart

```sh
origo new hello && cd hello
go mod tidy
origo dev                  # serve on http://127.0.0.1:8080, restarting on every save
```

From a second terminal, the example command answers on every channel:

```sh
curl -fsS http://127.0.0.1:8080/hello -H 'Content-Type: application/json' -d '{"name":"Ada"}'
origo hello --name Ada     # origo builds the app and runs its command
origo route:list           # every command and its bindings
```

Add the next command with its test; `--register` adds the line that binds it to `routes/routes.go` (without it, the line is printed to paste), and `origo dev` picks it up on save:

```sh
origo make:command --register --summary "says goodbye" hello.Farewell
origo check                # find mistakes without running the app
```

### The origo command

`origo new myapp --with=http,cli,mcp` creates an app laid out like [`examples/todoapp`](examples/todoapp): `main.go`, `bootstrap`, `config`, `routes`, an example command with its parity test, `go.mod`, `.env.example`, a Justfile and a README. It never overwrites a file, and `--dry-run` lists what it would create. The other channels are `ws`, `cron`, `grpc`, `db` (PostgreSQL and migrations) and `sqlite` (the same on a SQLite file, with no server). Inside the app, `origo make:command todos.Complete` writes `todos/complete.go` with its parity test and prints the line to add to `routes.Register`, or adds it with `--register`; `origo make:model Post --migration --factory` and `origo make:migration add_title_to_posts_table` do the same for the database, `origo make:event todos.Completed`, `make:middleware auth.RequireAdmin`, `make:job todos.PurgeExpired --schedule "0 3 * * *"` and `make:module payments` write an event, middleware, a scheduled job or an `origo.Register` module with its test, and `origo make:resource Post --channels=http,cli --register` writes the model, its migration and factory and CRUD commands with a test against the database, and registers them in `routes`, `bootstrap` and `migrations.All` (`--register` edits only those files, adds each entry once, and changes nothing when a file is not laid out as `origo new` writes it), and `origo model:show Post` prints the table, columns, relationships with their keys and hooks the runtime will map, from the source, without a database. `origo dev` rebuilds and restarts the app on every change the system reports (`--poll` for Docker volumes or NFS, `--watch-ext=svg` watches more files, `--exclude=web/dist` fewer), keeps the running app when the build fails, and runs the analyzer in the background. `origo openapi:dump -o openapi.json --ts web/api.d.ts` exports the OpenAPI document and its TypeScript types (`openapi-typescript` through `bunx`, `pnpm dlx` or `npx`, whichever is installed), `origo proto:dump -o proto` the gRPC `.proto` files. Before a deploy, `origo check --deploy --env-file prod.env` reports what the configuration lacks for production (missing variables, `APP_ENV`, the docs UI, loopback-only hosts, disabled timeouts, a database URL without TLS, ...) without printing a value. `origo command:call posts.Create --json '{"title":"Example"}'` runs one command through the Call pipeline and prints its result (`--yes` confirms a command that asks to; the Call view has no header, cookie or flag, so a command behind authentication read from one fails as from a Go `Call`). `origo event:list` and `origo schedule:list` show the events and the cron jobs with their next run (`event:list --dispatches` adds where the source dispatches each event, and the events dispatched that nothing declares), and `origo schedule:run todos.Service.PurgeExpired` runs one job now. In CI, `origo diff --against api.json` compares the app's contract with a committed `origo manifest:dump -o api.json` and fails on breaking changes: a removed binding, a newly required input, a removed field. It names the changes it cannot classify, such as a changed type, and ignores source positions, ordering and renamed functions. `origo completion bash|zsh|fish|powershell` prints the script that completes origo's commands, their flags and the values of those flags, such as the channels of `--with` or the packages of `make:command`, and the app's own commands and flags from the manifest `origo dev` keeps (`origo completion -h` says where to load it).

### Without the origo command

An app is a plain Go program, and `origo` only needs its main package. Save this as `main.go` in a module that requires `github.com/go-origo/origo`. The `json:"name"` tag names the HTTP body field, CLI flag, and MCP argument.

```go
package main

import (
	"context"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/cli"
	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/mcp"
	"github.com/go-origo/origo/web"
)

type GreetInput struct {
	Name string `json:"name" validate:"required,max=40"`
}

type Greeting struct {
	Message string `json:"message"`
}

func Greet(_ context.Context, in GreetInput) (Greeting, core.NoErrors) {
	return Greeting{Message: "Hello, " + in.Name + "!"}, nil
}

func main() {
	origo.Run(origo.Options[core.App]{
		Config: origo.Config{
			App:  origo.AppConfig{Name: "greetings"},
			HTTP: &web.Config{},
			CLI:  &cli.Config{},
			MCP:  &mcp.Config{},
			// WS and Cron are nil, so the app has no WebSocket or cron channel.
		},
		Routes: func(app *core.App) {
			app.HTTP("POST /greet").CLI("greet").MCP("greet").Command(Greet)
		},
	})
}
```

Start HTTP with `origo dev` (or `go run .`) in one terminal and run `curl` in another. CLI and MCP run separately.

```sh
curl -fsS http://localhost:8080/greet -H 'Content-Type: application/json' -d '{"name":"Ada"}'
curl -fsS http://localhost:8080/openapi.json

origo greet --name Ada     # or: go run . greet --name Ada

printf '%s\n' '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"greet","arguments":{"name":"Ada"}}}' \
  | origo mcp
```

`origo.Run` creates the app from `Options`, calls `Routes`, builds it, and runs one command when there are arguments or every server until SIGINT/SIGTERM. On failure it prints the error and exits with `core.ExitCode`. When you need the built `*App` back without starting it — for tests (`httptest`, `app.Exec`, `Call`), `defer` cleanup in `main`, or mounting `web.Handler(app)` in an existing server — call `origo.New(opts)` instead.

Each channel in `origo.Config` is a pointer: nil leaves the channel out, and `&web.Config{}` enables it with defaults. `App.Name` and `App.Version` fill the OpenAPI title and version, the MCP server info, and the CLI help title unless the channel sets its own. Channels from other modules, such as gRPC, go in `Channels`; the built-in ones can only be set through their own field. Bigger apps keep `main.go` to `origo.Run(bootstrap.Options())`, with the config and the routes in their own packages (see [`examples/todoapp`](examples/todoapp)).

Call `TodoCreated.Dispatch(ctx, todo)` or `TodoUpdated.Dispatch(ctx, key, todo)` with the command context. Origo uses the current app’s dispatcher and runs local listeners registered with `app.On(event).Command(fn)`. Set `origo.Config.Broker` once for [WebSocket push](https://go-origo.github.io/website/docs/how-to/websocket). Only events exposed through `app.WS(...).Subscribe(event, authorize)` or listed in `Config.Broadcast` reach the broker. Workers can publish through `Config.Broadcast` without enabling WebSocket.

Environment variables (from the process and an optional `.env` file, where process variables win) override enabled channel settings automatically — for example `APP_NAME`, `HTTP_ADDR`, `HTTP_SHUTDOWN_TIMEOUT`, `HTTP_MAX_BODY_BYTES`, `MCP_PATH`, `WS_PATH`, or `CRON_LOCATION`. Set `Options.EnvPrefix` to namespace built-in variable names, use `Options.Configure(cfg, env)` for custom settings, or pass `Env: origo.NewEnv(nil)` in tests to stay isolated from the host environment. Invalid values fail closed in `New`/`Run` with the variable name, and disabled (`nil`) channels are never enabled by environment variables.

Keep the command handle when you register it in `Routes` to call it from Go code, such as another command or a worker, once `origo.New` or `origo.Run` has built the app:

```go
var greet *core.Command[GreetInput, Greeting]

Routes: func(app *core.App) {
	greet = app.HTTP("POST /greet").CLI("greet").Command(Greet)
},

// later, in Go code that returns (Greeting, error):
out, err := greet.Call(ctx, GreetInput{Name: "Ada"})
return out, err
```

## How it works

Origo splits work between startup (`Build()`) and execution:

```mermaid
flowchart LR
  subgraph Transports
    HTTP["HTTP / OpenAPI 3.1"]
    CLI["CLI"]
    MCP["MCP 2025-03-26"]
    WS["WebSocket"]
    GRPC["gRPC"]
    Cron["Cron"]
    Call["Go Call"]
  end

  subgraph Pipeline["Compiled once at Build()"]
    MW["Middleware"]
    Bind["ext Resolvers & Decode"]
    Transform["InTransform"]
    Validate["50 Rules & Validate()"]
    Cmd["Typed Command"]
    Encode["Channel Output / Typed Error"]
  end

  HTTP --> MW
  CLI --> MW
  MCP --> MW
  WS --> MW
  GRPC --> MW
  Cron --> MW
  Call --> MW
  MW --> Bind --> Transform --> Validate --> Cmd --> Encode
```

1. **Startup validation.** Misconfigured tags, unbound exported fields, resolver cycles, duplicate routes, or broken `OnBuild` invariants fail fast with `file:line` diagnostics before a server starts listening.
2. **Shared execution pipeline.** Every transport decodes into the same typed input plan and runs the same resolvers, transforms, validation rules, middleware, and error translation.
3. **Transport-agnostic domain code.** Domain packages import only `core` (or plain Go types), never `web`, `cli`, `mcp`, `ws`, `cron`, or `grpc`.

## Channels

| Channel | How it runs commands |
| --- | --- |
| [HTTP + OpenAPI](https://go-origo.github.io/website/docs/how-to/http-openapi) | `net/http` routes, OpenAPI 3.1.0, Swagger UI, and RFC 9457 `application/problem+json` errors |
| [CLI](https://go-origo.github.io/website/docs/how-to/cli) | Flags, positional arguments, themed help, typo suggestions, confirmation prompts, and a `commands [--json]` listing of every channel binding |
| [MCP](https://go-origo.github.io/website/docs/how-to/mcp) | Protocol version `2025-03-26` over stdio and Streamable HTTP |
| [WebSocket](https://go-origo.github.io/website/docs/how-to/websocket) | Multiplexed JSON calls, streams, and authorized event subscriptions over RFC 6455 |
| [gRPC](https://go-origo.github.io/website/docs/how-to/grpc) | Unary and server-streaming RPCs via the separate `github.com/go-origo/origo/grpc` module |
| [Cron](https://go-origo.github.io/website/docs/how-to/cron) | Five-field schedules and shortcuts such as `@every` and `@daily` |

## Deploying Origo

- HTTP and gRPC listen on `127.0.0.1:8080` and `127.0.0.1:9090` by default. To expose a service, choose a bind address deliberately, configure TLS on the server or at a trusted proxy, and add authentication and authorization where your commands need them. Session IDs identify MCP sessions and carry no authentication. One client address holds at most 1024 MCP sessions: behind a reverse proxy, restore the client address with `web/middleware.RealIP`, or raise `MCP_MAX_SESSIONS_PER_CLIENT`. The memory cache holds at most 100,000 entries (`CACHE_MAX_ENTRIES`).
- MCP over HTTP and the WebSocket channel accept loopback hosts by default. For a public endpoint, add the exact host (including the port when sent) to the channel's `AllowedHosts`. Configure your proxy to accept and forward the intended authority. Requests without `Origin` still need a permitted host. A browser page may connect only from the same host and port, on loopback too: to use a frontend dev server on another port, list it in `AllowedOrigins` (`WS_ALLOWED_ORIGINS`, `MCP_ALLOWED_ORIGINS`), and set it only for browser origins you intend to trust. Use CSRF protection (`web.Config.CrossOrigin`) for ordinary HTTP routes that rely on browser cookies; `origo/session` already refuses unsafe cross-origin requests that carry its cookie.
- The HTTP channel serves the OpenAPI document at `/openapi.json` by default, including authenticated routes. Set `OpenAPIPath: "-"` to stop serving it publicly. Swagger UI is opt-in and can embed the document even with that route disabled. Leave `Docs` unset if you want neither route. Built-in Swagger UI assets are pinned with Subresource Integrity. Set integrity hashes for any custom external assets.
- For HTTP endpoints with bounded responses, set `WriteTimeout` to fit their latency budget (for example, 30 seconds). Leave it at zero if a blanket deadline would interrupt streams, and set connection limits at the reverse proxy. WebSocket `MaxInFlight` limits calls per connection.
- Bindings reject multiple values for the same header or cookie. `validate:"url"` accepts absolute HTTP or HTTPS URLs with a host. Apply destination policy separately if the application fetches a user-provided URL.
- Choose cron intervals that fit the job. The scheduler requires at least 1 ms for `@every`. With `Overlap` enabled, up to 16 runs of a job can execute simultaneously. Scheduled ticks at capacity are skipped and manual triggers return `cron.ErrJobRunning`.
- Custom `CLIFormat` methods write directly to the configured output. Sanitize untrusted text when writing it to a terminal. Run `origo check` only on trusted Go modules, as you would with `go build`.

## Benchmarks

The chart and table report median requests per second across three runs for each HTTP workload. The benchmarks used Go 1.27.4 on an AMD Ryzen 7 3700X with eight logical CPUs pinned to the server and eight to the load generator. `oha` ran each workload at 64 concurrent connections.

```mermaid
xychart-beta
    title "POST /jobs throughput (req/s, 64 concurrency, higher is better)"
    x-axis ["Chi", "Origo", "Echo", "Gin", "Rivaas", "Huma"]
    y-axis "Requests / sec" 0 --> 170000
    bar [157536, 154908, 145076, 137608, 126512, 108510]
```

| Framework | `GET /ping` | `POST /jobs` (JSON decode, validate, encode) | `POST /echo/large` |
| --- | ---: | ---: | ---: |
| Origo | 211,513 | 154,908 | 6,340 |
| Echo | 204,949 | 145,076 | 4,535 |
| Chi | 202,771 | 157,536 | 6,468 |
| Gin | 199,103 | 137,608 | 4,224 |
| Rivaas | 195,407 | 126,512 | 4,166 |
| Huma | 181,937 | 108,510 | 1,453 |

| Origo workload | p50 | p99 |
| --- | ---: | ---: |
| `GET /ping` | 0.21 ms | 1.61 ms |
| `POST /jobs` | 0.28 ms | 2.15 ms |
| MCP `tools/call` over Streamable HTTP | 0.32 ms | 5.18 ms |
| `POST /echo/large` | 5.02 ms | 62.09 ms |

Origo recorded 24.2 allocations per request on `POST /jobs` and 87,031 requests per second on MCP `tools/call`. See the [benchmark dashboard](https://go-origo.github.io/website/docs/reference/benchmarks) and [reproduction guide](bench/README.md).

## Examples

- [`examples/todoapp`](examples/todoapp): multi-channel app laid out Laravel-style (`main.go` → `bootstrap/`, `config/`, `routes/`), with auth extensions, validation, OpenAPI, CLI confirmation prompts, MCP resources and prompts, and cron jobs.
- [`examples/grpcapp`](examples/grpcapp): HTTP and unary gRPC service with reflection, health checks, and `.proto` export (`grpcapp proto`); gRPC is added through `origo.Config.Channels`.
- [`go-origo/website`](https://github.com/go-origo/website): full documentation and interactive benchmark dashboard.

## Contributing

Contributions are welcome. Read the [contributing guide](CONTRIBUTING.md), [code of conduct](CODE_OF_CONDUCT.md), and [roadmap](ROADMAP.md) before opening a pull request.

Run the local quality gates before pushing:

```sh
just check       # gofmt, staticcheck, golangci-lint, go vet, go test, origo check
just test-race   # race detector across root, grpc, and examples
```

## Star history

<a href="https://www.star-history.com/#go-origo/origo&Date">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="https://api.star-history.com/svg?repos=go-origo/origo&type=Date&theme=dark">
    <source media="(prefers-color-scheme: light)" srcset="https://api.star-history.com/svg?repos=go-origo/origo&type=Date">
    <img alt="Star History Chart" src="https://api.star-history.com/svg?repos=go-origo/origo&type=Date">
  </picture>
</a>

## License

Origo is released under the [MIT License](LICENSE).
