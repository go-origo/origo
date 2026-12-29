# Contributing to Origo

Here is the local setup, task runner commands, coding rules, and PR checklist for `origo`.

Participation in this project follows our [Code of Conduct](CODE_OF_CONDUCT.md).

## Prerequisites

- **Go 1.27.5+** (matching [`go.mod`](go.mod))
- [`just`](https://github.com/casey/just) task runner
- [`staticcheck`](https://staticcheck.dev/) (`honnef.co/go/tools/cmd/staticcheck@v0.8.2`, configured in [`staticcheck.conf`](staticcheck.conf))
- [`golangci-lint`](https://golangci-lint.run/) v2.15+ (configured in [`.golangci.yml`](.golangci.yml))
- [`goreleaser`](https://goreleaser.com/) v2.20+ (optional, for `just release-check`)

## Local Workflow

Clone the repository and run the baseline checks:

```bash
git clone https://github.com/go-origo/origo.git
cd origo
just ci
```

Common [`Justfile`](Justfile) recipes:

- `just fmt`: format Go files with `gofmt -w .`
- `just fmt-check`: check formatting without modifying files
- `just staticcheck`: run `staticcheck ./...` using `staticcheck.conf`
- `just lint`: run `golangci-lint run ./...`
- `just test`: test each module separately. Use `GOWORK=off just test` to ignore an existing workspace and check the published dependencies. When `grpc`, `session` or another module here needs root code that no release has, require the pushed commit in its `go.mod` (`GOPROXY=direct go -C session get github.com/go-origo/origo@<commit>`, then `go mod tidy`); the next release replaces it.
- `just test-workspace`: test gRPC and the examples against this checkout in a temporary Go workspace. The script removes the workspace on exit and leaves the module files unchanged.
- `just test-race`: run `go test -race -count=1 ./...`
- `just test-cover`: run race-enabled coverage report (`coverage.out`)
- `just bench`: run benchmarks with allocation reporting (`-benchmem`)
- `just fuzz`: run short (`3s`) fuzz sweeps across all discovered `Fuzz*` targets (`just fuzz 15s` to extend)
- `just build`: compile all packages, `grpc/`, and the `examples/` module without errors
- `just check`: fast local check (`fmt-check`, `staticcheck`, `lint`, `vet`, `test`, `check-commands`)
- `just ci`: full local CI suite (`check` gates without the plain `test` run, then `test-cover` as the single race-enabled run, `test-workspace`, `build`, and non-optimized `TestErrorIdentity`)
- `just release-check`: check `.golangci.yml` and `.goreleaser.yml`

## Coding Conventions

- **Zero external runtime dependencies**: Keep `go.mod` free of third-party dependencies.
- **Respect package boundaries**:
  - Core (`core`) never imports channel packages (`web`, `cli`, `mcp`, `cron`, `ws`, `grpc`).
  - Transport-only contracts live in `internal/channel` and are gated by `channel.Key`.
  - Shared OpenAPI/JSON Schema types live in `openapi`.
- **Precompile during `Build()`**: Avoid runtime reflection, regex compilation, or struct-tag parsing on per-request hot paths.
- **Use shared JSON helpers**: Call `channel.MarshalJSON*` / `channel.UnmarshalJSON` so `time.Duration` and `encoding/json/v2` behavior stay uniform across channels.
- **Preserve Go 1.27 `Result[L]` error identity**: Always assign generic calls returning `Result[L]` to a local variable before returning as `error` (see [AGENTS.md](AGENTS.md) and [`docs/reproducers/go127-result-identity`](docs/reproducers/go127-result-identity/README.md)).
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

We use [Conventional Commits](https://www.conventionalcommits.org/):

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
- [ ] Documentation (`README.md`, `ROADMAP.md`, and `go-origo/website`) updated for any public API or behavioral change
- [ ] [`CHANGELOG.md`](CHANGELOG.md) has an entry under `Unreleased` if users notice the change ([what to write](AGENTS.md#collaboration-rules))
- [ ] Commit messages follow Conventional Commits


## Releasing the Go modules

1. In `CHANGELOG.md`, rename `Unreleased` to `vX.Y.Z - YYYY-MM-DD`, add an empty `Unreleased` above it, and merge that. The section becomes the notes of the release, which fails without it. Then push the root tag `vX.Y.Z` and wait for the release workflow to finish. Check that the root version resolves through the public Go module proxy with `GOPROXY=https://proxy.golang.org go mod download github.com/go-origo/origo@vX.Y.Z`.
2. In `grpc/go.mod`, remove the local `replace github.com/go-origo/origo => ..` and set the root requirement to the published version. Run `go -C grpc mod tidy` and `just test`, then commit the module changes.
3. Push the gRPC tag `grpc/vX.Y.Z` from that commit. The workflow checks that `grpc/go.mod` points directly to a stable root tag available from the public Go module proxy and has no replacements. Once the workflow passes, verify the release from a separate Go module with `go get github.com/go-origo/origo/grpc@vX.Y.Z`.
4. Bump the examples to the new release: `go -C examples get github.com/go-origo/origo@vX.Y.Z github.com/go-origo/origo/grpc@vX.Y.Z && go -C examples mod tidy`, then `just test`. The `examples/` module has no `replace` directives, so standalone tests use published framework versions. Run `just test-workspace` to check unpublished changes.
