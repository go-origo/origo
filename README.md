<p align="center">
  <img src="docs/logo.svg" alt="Origo gopher" width="112" height="112">
</p>

<h1 align="center">Origo</h1>

<p align="center">Run the same typed Go command over HTTP, CLI, MCP, WebSocket, gRPC, and cron, or call it directly from Go.</p>

<p align="center">
  <a href="https://github.com/go-origo/origo/actions/workflows/ci.yml"><img src="https://github.com/go-origo/origo/actions/workflows/ci.yml/badge.svg" alt="CI"></a>
  <a href="go.mod"><img src="https://img.shields.io/badge/Go-1.27%2B-00ADD8?logo=go&amp;logoColor=white" alt="Go 1.27+"></a>
  <a href="LICENSE"><img src="https://img.shields.io/badge/license-MIT-blue" alt="MIT license"></a>
</p>

<p align="center">
  <a href="#quickstart">Quickstart</a> ·
  <a href="#channels">Channels</a> ·
  <a href="#benchmarks">Benchmarks</a> ·
  <a href="https://go-origo.github.io/website/docs">Docs</a>
</p>

Origo takes its name from the Latin *origo*, meaning "origin" or "source". A command is a Go function with typed input and output and a `core.Result[...]` return value that declares its public errors.

At `Build()`, Origo inspects struct tags and compiles input binding, validation, and resolver graphs once for all calls, then generates the OpenAPI document and MCP tool schemas. The root module uses only Go's standard library.

## Quickstart

Requires Go 1.27 or later.

```sh
mkdir hello-origo
cd hello-origo
go mod init example.com/hello-origo
go get github.com/go-origo/origo
```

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

Save the command handle as `greet` when you register it. Check `app.Build()` for errors before using the handle in a Go function that returns `(Greeting, error)`.

```go
out, err := greet.Call(context.Background(), GreetInput{Name: "Ada"})
return out, err
```

## Channels

| Channel | How it runs commands |
| --- | --- |
| [HTTP](https://go-origo.github.io/website/docs/channels/http-openapi) | `net/http` routes, OpenAPI 3.1.0, and RFC 9457 `application/problem+json` errors |
| [CLI](https://go-origo.github.io/website/docs/channels/cli) | Flags, positional arguments, help, typo suggestions, and confirmation prompts |
| [MCP](https://go-origo.github.io/website/docs/channels/mcp) | Protocol version `2025-03-26` over stdio and Streamable HTTP |
| [WebSocket](https://go-origo.github.io/website/docs/channels/websocket) | Multiplexed JSON calls over RFC 6455 |
| [gRPC](https://go-origo.github.io/website/docs/channels/grpc) | Unary RPCs via the separate `github.com/go-origo/origo/grpc` module |
| [Cron](https://go-origo.github.io/website/docs/channels/cron) | Five-field schedules and shortcuts such as `@every` and `@daily` |

Origo has 41 built-in validation rules. It rejects unknown JSON keys during decoding and restricts `ext:"..."` input fields to resolvers. HTTP maps undeclared errors to a generic `500`. Extensions can enforce their own rules with `OnBuild`.

## Benchmarks

The table reports median requests per second across three runs for each HTTP workload. The benchmarks used Go 1.27.4 on an AMD Ryzen 7 3700X with eight logical CPUs pinned to the server and eight to the load generator. `oha` ran each workload at 64 concurrent connections.

| Framework | `GET /ping` | `POST /jobs` (JSON decode, validate, encode) | `POST /echo/large` |
| --- | ---: | ---: | ---: |
| Origo | 187,524 | 140,864 | 4,428 |
| `net/http` | 207,639 | 156,378 | 3,912 |
| Echo | 200,497 | 154,640 | 4,634 |
| Chi | 199,535 | 149,382 | 3,906 |
| Gin | 185,534 | 130,907 | 3,997 |
| Huma | 175,252 | 105,805 | 1,450 |

| Origo workload | p50 | p99 |
| --- | ---: | ---: |
| `GET /ping` | 0.23 ms | 1.80 ms |
| `POST /jobs` | 0.30 ms | 2.40 ms |
| `POST /echo/large` | 4.56 ms | 90.79 ms |
| MCP `tools/call` over Streamable HTTP | 0.33 ms | 5.35 ms |

Origo recorded 30.7 allocations per request on `POST /jobs` and 83,947 requests per second on MCP `tools/call`. See the [benchmark dashboard](https://go-origo.github.io/website/docs/guides/benchmarks) and [reproduction guide](bench/README.md).

## Examples and contributing

Start with the [quickstart guide](https://go-origo.github.io/website/docs/quickstart) or browse the [todo app](examples/todoapp), the [gRPC example](examples/grpcapp), and the [docs source](https://github.com/go-origo/website).

Run `just check` before opening a PR. The checks include [`origo-check`](cmd/origo-check), a standard-library analyzer that flags unregistered exported commands, unclosed chains, and discarded `.Branch()` results. See the [contributing guide](CONTRIBUTING.md).

## License

[MIT](LICENSE)
