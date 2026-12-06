# Contributing to Origo

Here is the local setup, task runner commands, coding rules, and PR checklist for `origo`.

Participation in this project follows our [Code of Conduct](CODE_OF_CONDUCT.md).

## Prerequisites

- **Go 1.27.4+** (matching [`go.mod`](go.mod))
- [`just`](https://github.com/casey/just) task runner
- [`staticcheck`](https://staticcheck.dev/) (`honnef.co/go/tools/cmd/staticcheck@v0.8.2`, configured in [`staticcheck.conf`](staticcheck.conf))
- [`golangci-lint`](https://golangci-lint.run/) v2.15+ (configured in [`.golangci.yml`](.golangci.yml))
- [`goreleaser`](https://goreleaser.com/) v2.20+ (optional, for `just release-check`)

## Local Workflow

Clone the repository and run the baseline checks:

```bash
git clone https://github.com/origo-go/origo.git
cd origo
just ci
```

Common [`Justfile`](Justfile) recipes:

- `just fmt`: format Go files with `gofmt -w .`
- `just fmt-check`: check formatting without modifying files
- `just staticcheck`: run `staticcheck ./...` using `staticcheck.conf`
- `just lint`: run `golangci-lint run ./...`
- `just test`: run `go test ./...`
- `just test-race`: run `go test -race -count=1 ./...`
- `just test-cover`: run race-enabled coverage report (`coverage.out`)
- `just bench`: run benchmarks with allocation reporting (`-benchmem`)
- `just fuzz`: run short (`3s`) fuzz sweeps across all discovered `Fuzz*` targets (`just fuzz 15s` to extend)
- `just build`: compile all packages and `examples/todoapp` without errors
- `just check`: fast local check (`fmt-check`, `staticcheck`, `lint`, `vet`, `test`, `check-commands`)
- `just ci`: full local CI suite (`check` gates without the plain `test` run, then `test-cover` as the single race-enabled run, `build`, and non-optimized `TestErrorIdentity`)
- `just release-check`: check `.golangci.yml` and `.goreleaser.yml`

## Coding Conventions

- **Zero external runtime dependencies**: Keep `go.mod` free of third-party dependencies.
- **Respect package boundaries**:
  - Core (`core`) never imports channel packages (`web`, `cli`, `mcp`, `cron`, `ws`, `grpc`).
  - Transport-only contracts live in `internal/channel` and are gated by `channel.Key`.
  - Shared OpenAPI/JSON Schema types live in `openapi`.
- **Precompile during `Build()`**: Avoid runtime reflection, regex compilation, or struct-tag parsing on per-request hot paths.
- **Use shared JSON helpers**: Call `channel.MarshalJSON*` / `channel.UnmarshalJSON` so `time.Duration` and `encoding/json/v2` behavior stay uniform across channels.
- **Preserve Go 1.27 `Result[L]` error identity**: Always assign generic calls returning `Result[L]` to a local variable before returning as `error` (see [AGENTS.md](AGENTS.md) and [ADR-008](docs/ARCHITECTURE_DECISIONS.md#adr-008-go-127-resultl-interface-conversion-workaround)).
- **Document exported symbols, skip obvious noise**: Put concise, idiomatic GoDoc on every package and exported symbol. Outside GoDoc, comment only non-obvious *why* invariants, and avoid decorative banners or comments that restate *what* the code does.

See also [AGENTS.md](AGENTS.md) and the Go standards under `docs/go/` when present.

## Testing & Benchmark Workflow

1. Add focused unit tests beside the modified package (`*_test.go`), covering both happy paths and fail-closed error cases.
2. Add or update cross-channel parity tests in `core/transport_integration_test.go` or `examples/todoapp/` when changing shared pipeline behavior.
3. Run the non-optimized error identity check whenever touching `core/app.go`, `core/command.go`, `core/errors.go`, or generic signatures:
   ```bash
   go test -gcflags="all=-N -l" -run TestErrorIdentity -count=1 ./...
   ```
4. If modifying hot paths (input decoding, validation, JSON serialization, HTTP/CLI/MCP dispatch), compare before/after with `just bench` (and `benchstat` if available).
5. If modifying parsers or untrusted input handlers, run `just fuzz` and add regression corpus cases for any discovered edge cases.

## Commit Messages

We use [Conventional Commits](https://www.conventionalcommits.org/) (consumed by [`.goreleaser.yml`](.goreleaser.yml) to generate release changelogs):

- `feat(scope): ...`: new user-facing capability
- `fix(scope): ...`: bug fix
- `perf(scope): ...`: performance or allocation improvement
- `docs(scope): ...`: documentation changes
- `test(scope): ...`: tests, fuzz targets, or benchmarks
- `refactor(scope): ...`: code restructuring without behavior change
- `chore(scope): ...`: tooling, CI, or maintenance

## Pull Request Checklist

Before opening a pull request, verify:

- [ ] `just ci` passes with zero errors and zero lint issues
- [ ] `just release-check` passes if tooling/release files changed
- [ ] No unintended changes to `go.mod` or untracked artifacts (`coverage.out`, compiled binaries)
- [ ] Documentation (`README.md`, `ROADMAP.md`, `docs/ARCHITECTURE_DECISIONS.md`) updated for any public API or behavioral change
- [ ] Commit messages follow Conventional Commits


## Releasing the Go modules

1. Tag the root module as `vX.Y.Z`. The release workflow tests the modules and runs GoReleaser for the root tag.
2. Update the root requirement in `grpc/go.mod` and `examples/grpcapp/go.mod` to the published root version. The channel currently requires a pseudo-version and a local `replace github.com/origo-go/origo => ..` for development: remove that `replace` from `grpc/go.mod` and require the tagged `vX.Y.Z` instead. The example keeps its `v0.0.0` placeholder and local replacements. Run `go mod tidy` in both modules and commit the updates.
3. Tag the gRPC channel as `grpc/vX.Y.Z` from the commit with the updated requirements. The release workflow fails a `grpc/v*` tag if `grpc/go.mod` still has a `replace` directive or a `v0.0.0-` pseudo-version for `github.com/origo-go/origo`, then verifies the prefixed tag. The Go module proxy resolves it as a gRPC module version. The example is a checkout-only module and needs no release tag.
