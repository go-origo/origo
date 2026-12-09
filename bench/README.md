# Benchmarking Origo

Run these commands from the repository root on Linux or macOS with the project's Go toolchain, Just, Git, and oha 1.17. Linux is the reference platform; on macOS the runner samples CPU, RSS, and descriptors with `ps` and `lsof`, and `taskset` pinning and governor checks are unavailable.

```sh
just bench-quick
just bench-report
just bench-publish
```

`bench-quick` exercises the full pipeline with shorter runs. `bench-report` writes one schema-version-1 report to `bench/results/<UTC date>-<shortcommit>.json` and copies the same data to `bench/results/latest.json`. Both paths are ignored by Git. `bench-publish` copies the latest report into the website data directory. With `-out path`, the runner writes only to that path.

Once published to `website/src/data/bench/latest.json`, two views update from that same dataset:

- **Public documentation view** (`/docs/guides/benchmarks`): simplified user-facing highlights, workload comparisons, latency percentiles, scaling, startup footprint, and summary table.
- **Internal team telemetry dashboard** (`/internal/benchmarks`): unlisted (`noindex`) full-width engineering view with HDR percentiles, histograms, GC/resource timelines, soak timeline, Go microbenchmarks, and a local `bench/results/*.json` file loader.

Use `just bench-report -h` for all flags. This example isolates the server and load generator on separate CPU sets and measures the job endpoints with a 10-minute soak.

```sh
just bench-report -scenario 'http-(get-param|post-json)' -server-cpus 0-3 -load-cpus 4-7 -gomaxprocs 4 -rate 5000 -soak 10m
```

- Main runs default to a 2-second warmup, three 3-second runs, and 64 concurrent connections (~14–15 minutes total across all 6 frameworks). Set `-rate 0` to skip fixed-rate runs.
- The scaling sweep defaults to `http-get-param` (`-scaling-scenarios`) with a 1-second warmup (`-scaling-warmup`) and three 2-second runs per point at 1, 8, 32, 128, and 512 concurrent connections. Set `-scaling=` to skip it.
- Go microbenchmarks default to 3 repeats at `500ms` each (`-micro-count 3 -micro-time 500ms`). `-skip-micro` also omits Build measurements. `-skip-macro` skips load and scaling. Startup is measured in both cases.
- Use `just bench-compare main` to compare against `main`. CI no longer runs it on every PR: start the "Benchmark comparison" workflow by hand from the Actions tab (input `base`, default `main`) when a change touches hot paths. It runs ten microbenchmark repeats at each revision in detached worktrees and writes `bench/results/benchstat.csv`. The gate rejects sec/op increases above 10% for a geomean of benchmarks present on both revisions or above 15% for an individual benchmark with p < 0.05. Hosted runner results are noisy, so use the same local machine for close comparisons.

## Prepare the machine

- Set the CPU governor to `performance`. The runner warns if it observes another governor or cannot read it.
- Disable turbo boost, keep the machine plugged in, and let temperatures settle.
- Close CPU-heavy applications and avoid other load. Use `-server-cpus` and `-load-cpus` with `taskset` on separate physical cores where possible.
- Keep the machine, toolchain, CPU affinity, and flags consistent across comparisons.

## Read the report

Latency and throughput headlines use medians across runs. Resource summaries, histograms, and timelines come from the same representative run at median throughput. For an even number of runs, the runner uses the upper middle run for those fields. The error scenario expects a 404 and counts other statuses or transport failures as errors.

The separate metrics listener is read-only and sampled every 100 ms. Its small allocation, CPU, and descriptor costs are included in the server measurements. CPU time assumes Linux `USER_HZ=100`. The reported GC pauses use upper bounds of the runtime histogram buckets. Oha omits latency standard deviation in JSON, so the runner estimates it from histogram midpoints. The timeline reports server resources and GC samples. Throughput comes from oha's run totals. The Build benchmark times Build after registering each set of commands.

## Multi-framework comparisons (Phase 5)

`bench/competitors` is an isolated nested Go module keeping third-party framework dependencies completely out of the root `go.mod`. Each competitor builds into its own stripped binary (`-ldflags="-s -w"`) and implements the exact same 7 HTTP endpoints, JSON payloads, validation rules, RFC 9457 `application/problem+json` error shape, and `runtime/metrics` listener:

- `origo` (`bench/stress`)
- `chi` (`github.com/go-chi/chi/v5` + `encoding/json/v2`)
- `gin` (`github.com/gin-gonic/gin` in release mode + `ShouldBindJSON`)
- `echo` (`github.com/labstack/echo/v5` + `c.Bind`)
- `huma` (`github.com/danielgtaylor/huma/v2` on `humachi` + native validation/OpenAPI schema + `StatusError`)
- `rivaas` (`rivaas.dev/app` on `rivaas.dev/router` + `c.Bind` binding/validation, default middleware disabled)

The `http-middleware` scenario measures the same five pre-handler context updates across frameworks. Origo registers them as `Before` hooks and resolves the uppercase value through `Resolver`. The competitor servers use their native middleware and compute the uppercase value in the handler.

Fiber is intentionally excluded because it runs on `fasthttp` rather than Go's standard `net/http` server, making direct framework-layer comparisons against `net/http` frameworks not apples-to-apples. Bare `net/http` handlers are also excluded because `net/http` is the shared foundation rather than a framework providing routing, binding, validation, and structured error handling.

`mcp-tools-call` runs exclusively against `origo` (MCP is not part of the HTTP-only competitor servers).

### Dedicated Linux machine runbook

1. Verify host readiness and inspect suggested CPU isolation ranges:

```sh
just bench-check
```

2. Lock CPU governors to `performance` and disable turbo boost (saves previous state for later restore):

```sh
sudo ./bench/scripts/tune-linux.sh enable
```

3. Run parity checks + full 6-framework suite (~14–15m) + publish + rebuild the docs site:

```sh
./bench/scripts/run-dedicated.sh --publish
```

   For a fast smoke run (~2.5m), pass `--quick`; for an extended run (5s warmup, 5 × 10s runs, 2-route scaling, 5 × 1s micro), pass `--thorough`; for an optional sustained soak test on `origo`, pass e.g. `--soak 5m`.

4. Restore previous CPU frequency and turbo settings:

```sh
sudo ./bench/scripts/tune-linux.sh restore
```
