<p align="center">
  <img src="docs/logo.svg" alt="Origo gopher" width="112" height="112">
</p>

<h1 align="center">Origo</h1>

<p align="center">
  Write a typed Go function once and run it over HTTP, CLI, MCP, WebSocket, or gRPC.<br>
  You can also schedule it with cron or call it directly from Go.
</p>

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
  <a href="#quickstart">Quickstart</a> ·
  <a href="#how-it-works">How it works</a> ·
  <a href="#channels">Channels</a> ·
  <a href="#examples">Examples</a> ·
  <a href="https://go-origo.github.io/website/docs">Docs</a>
</p>

## Features

- The root module uses only the Go standard library.
- Struct tags define input validation, OpenAPI schemas and MCP tool arguments.
- Typed errors map to HTTP and gRPC status codes and CLI exit codes.
- Commands share middleware and can stream results as they arrive.
- Optional modules add authentication, sessions, caching, background jobs and OpenTelemetry tracing.
- [Database models](database/README.md) support PostgreSQL and SQLite.
- [The Origo CLI](https://go-origo.github.io/website/docs/how-to/origo-command) generates commands, checks your code and lists routes.

## Quickstart

Requires Go 1.27 or later.

```sh
go install github.com/go-origo/origo/cmd/origo@latest
origo new shop
cd shop
origo dev --migrate
```

The new app is a complete API with accounts, a database, sessions, cache, mail and files.
It needs no server and no account: the database is a SQLite file and mail goes to the log.
From another terminal:

```sh
curl http://127.0.0.1:8080/api/register \
  --json '{"name":"Ada","email":"ada@example.com","password":"correct horse"}'
```

Production changes only the environment, such as `DATABASE_URL=postgres://...`.
`origo add docker` writes the Dockerfile to deploy the app.

`origo new greeter --minimal` writes one example command instead, and
`origo new api --with=sqlite,auth,mail` only what you list and what that needs. `origo add`
installs and wires the rest later, such as `origo add mail/resend session/redis`;
`origo add -h` lists what there is.

## How it works

A minimal app binds one Go function to three channels in `routes/routes.go`.

```go
api := a.HTTP("/api").Branch()

api.HTTP("POST /hello").CLI("hello").MCP("hello").
    Doc(core.Doc{Summary: "Greets someone by name"}).
    Command(hello.Greet)
```

The `json:"name"` tag gives the HTTP field, CLI flag and MCP argument the same name.
Origo validates the input before calling `hello.Greet` on any of them.

```sh
origo hello --name Ada
curl http://127.0.0.1:8080/api/hello --json '{"name":"Ada"}'
```

```json
{"message":"Hello, Ada!"}
```

## Channels

| Channel | How you call a command |
| --- | --- |
| [HTTP + OpenAPI](https://go-origo.github.io/website/docs/how-to/http-openapi) | HTTP routes with an OpenAPI 3.1 spec |
| [CLI](https://go-origo.github.io/website/docs/how-to/cli) | Flags and positional arguments |
| [MCP](https://go-origo.github.io/website/docs/how-to/mcp) | Tools over stdio or Streamable HTTP |
| [WebSocket](https://go-origo.github.io/website/docs/how-to/websocket) | JSON calls, streams and event subscriptions |
| [gRPC](https://go-origo.github.io/website/docs/how-to/grpc) | Unary and server-streaming RPCs |
| [Cron](https://go-origo.github.io/website/docs/how-to/cron) | Cron expressions or intervals such as `@every 5m` |
| Go | Call `cmd.Call(ctx, input)` directly |

## Examples

- [Todo app](examples/todoapp) shares commands across HTTP, CLI and MCP.
- [gRPC app](examples/grpcapp) serves HTTP and gRPC and exports `.proto` files.

## Contributing

Read the [contributing guide](CONTRIBUTING.md) and [code of conduct](CODE_OF_CONDUCT.md).
Run `just check` and `just test-race` before pushing.

[Roadmap](ROADMAP.md) · [Benchmarks](bench/README.md) · [MIT license](LICENSE)

## Star history

<a href="https://www.star-history.com/#go-origo/origo&Date">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="https://api.star-history.com/svg?repos=go-origo/origo&type=Date&theme=dark">
    <source media="(prefers-color-scheme: light)" srcset="https://api.star-history.com/svg?repos=go-origo/origo&type=Date">
    <img alt="Star History Chart" src="https://api.star-history.com/svg?repos=go-origo/origo&type=Date">
  </picture>
</a>
