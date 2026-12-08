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
- **41 built-in validation rules.** Recursive struct, slice, array, and pointer checks with custom `Rule[T]`, `InTransform`, and cross-field `Validate` hooks.
- **Typed error categories.** Declare expected failures with `core.Err`..`core.Err8`; Origo maps them to HTTP status codes, RFC 9457 `application/problem+json`, gRPC status codes, and `core.ExitCode`.
- **Composable extensions.** Embed `core.Core[App]` and `core.Ext[S]` to add chainable branch methods, cross-channel or per-channel middleware, `Before` hooks, `Decorate` singletons, and `Lazy[T]` resources.
- **Built-in static analyzer.** [`origo-check`](cmd/origo-check) catches unregistered exported commands, unclosed chains, and discarded `.Branch()` results.

## Installation

Requires Go 1.27 or later.

```sh
go get github.com/go-origo/origo
```

Optional modules and tools:

```sh
# Unary gRPC channel (separate module so grpc-go stays out of the root go.mod)
go get github.com/go-origo/origo/grpc

# Static analyzer for command wiring
go install github.com/go-origo/origo/cmd/origo-check@latest
```

## Quickstart

Save this as `main.go`. The `json:"name"` tag names the HTTP body field, CLI flag, and MCP argument.

```go
package main

import (
	"context"
	"fmt"
	"os"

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
	app := core.New(core.App{},
		web.New(web.Config{Addr: ":8080", Title: "Greetings"}),
		cli.New(cli.Config{}),
		mcp.New(mcp.Config{Name: "greetings"}),
	)
	app.HTTP("POST /greet").CLI("greet").MCP("greet").Command(Greet)

	if err := app.Run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(core.ExitCode(err))
	}
}
```

Start HTTP with `go run .` in one terminal and run `curl` in another. CLI and MCP run separately.

```sh
curl -fsS http://localhost:8080/greet -H 'Content-Type: application/json' -d '{"name":"Ada"}'
curl -fsS http://localhost:8080/openapi.json

go run . greet --name Ada

printf '%s\n' '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"greet","arguments":{"name":"Ada"}}}' \
  | go run . mcp
```

Save the command handle as `greet` when you register it. Check `app.Build()` for errors before calling it from Go code that returns `(Greeting, error)`.

```go
out, err := greet.Call(context.Background(), GreetInput{Name: "Ada"})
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
    Validate["41 Rules & Validate()"]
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
| [CLI](https://go-origo.github.io/website/docs/how-to/cli) | Flags, positional arguments, themed help, typo suggestions, and confirmation prompts |
| [MCP](https://go-origo.github.io/website/docs/how-to/mcp) | Protocol version `2025-03-26` over stdio and Streamable HTTP |
| [WebSocket](https://go-origo.github.io/website/docs/how-to/websocket) | Multiplexed JSON calls over RFC 6455 |
| [gRPC](https://go-origo.github.io/website/docs/how-to/grpc) | Unary RPCs via the separate `github.com/go-origo/origo/grpc` module |
| [Cron](https://go-origo.github.io/website/docs/how-to/cron) | Five-field schedules and shortcuts such as `@every` and `@daily` |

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

- [`examples/todoapp`](examples/todoapp): multi-channel app with auth extensions, validation, OpenAPI, CLI confirmation prompts, MCP resources and prompts, and cron jobs.
- [`examples/grpcapp`](examples/grpcapp): HTTP and unary gRPC service with reflection, health checks, and `.proto` export.
- [`go-origo/website`](https://github.com/go-origo/website): full documentation and interactive benchmark dashboard.

## Contributing

Contributions are welcome. Read the [contributing guide](CONTRIBUTING.md), [code of conduct](CODE_OF_CONDUCT.md), and [roadmap](ROADMAP.md) before opening a pull request.

Run the local quality gates before pushing:

```sh
just check       # gofmt, staticcheck, golangci-lint, go vet, go test, origo-check
just test-race   # race detector across root, grpc, and examples/grpcapp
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
