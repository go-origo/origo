# Task runner for github.com/go-origo/origo
set shell := ["bash", "-euo", "pipefail", "-c"]

website_dir := env("ORIGO_WEBSITE_DIR", "website")

# List available recipes.
default:
    @just --list

[doc("Run the unit and integration test suite.")]
[group("Testing")]
test:
    go test -shuffle=on ./...
    cd grpc && go test -shuffle=on ./...
    cd hash && go test -shuffle=on ./...
    cd cache && go test -shuffle=on ./...
    cd mail && go test -shuffle=on ./...
    cd sms && go test -shuffle=on ./...
    cd drive && go test -shuffle=on ./...
    cd image && go test -shuffle=on ./...
    cd httpclient && go test -shuffle=on ./...
    cd session && go test -shuffle=on ./...
    cd log && go test -shuffle=on ./...
    cd queue && go test -shuffle=on ./...
    cd auth && go test -shuffle=on ./...
    cd tracing && go test -shuffle=on ./...
    cd webhook && go test -shuffle=on ./...
    cd auth/passkeys && go test -shuffle=on ./...
    cd examples && go test -shuffle=on ./...

[doc("Test gRPC and examples against the local modules in a temporary Go workspace.")]
[group("Testing")]
test-workspace:
    bash .github/scripts/test-workspace.sh

[doc("Build the image of a new app with origo add docker, check /up and stop it with SIGTERM.")]
[group("Testing")]
test-docker:
    bash .github/scripts/test-docker.sh

[doc("Run the full test suite with the Go race detector enabled.")]
[group("Testing")]
test-race:
    go test -race -shuffle=on -count=1 ./...
    cd grpc && go test -race -shuffle=on -count=1 ./...
    cd hash && go test -race -shuffle=on -count=1 ./...
    cd cache && go test -race -shuffle=on -count=1 ./...
    cd mail && go test -race -shuffle=on -count=1 ./...
    cd sms && go test -race -shuffle=on -count=1 ./...
    cd image && go test -race -shuffle=on -count=1 ./...
    cd httpclient && go test -race -shuffle=on -count=1 ./...
    cd drive && go test -race -shuffle=on -count=1 ./...
    cd session && go test -race -shuffle=on -count=1 ./...
    cd log && go test -race -shuffle=on -count=1 ./...
    cd queue && go test -race -shuffle=on -count=1 ./...
    cd auth && go test -race -shuffle=on -count=1 ./...
    cd tracing && go test -race -shuffle=on -count=1 ./...
    cd webhook && go test -race -shuffle=on -count=1 ./...
    cd auth/passkeys && go test -race -shuffle=on -count=1 ./...
    cd examples && go test -race -shuffle=on -count=1 ./...

[doc("Run tests with race detection and atomic coverage reporting (text + coverage.html).")]
[group("Testing")]
test-cover:
    #!/usr/bin/env bash
    set -euo pipefail
    for module in . grpc hash cache mail sms drive image httpclient session log queue auth tracing webhook auth/passkeys examples; do
        go -C "$module" test -race -shuffle=on -coverprofile=coverage.out -covermode=atomic ./...
        go -C "$module" tool cover -func=coverage.out
        go -C "$module" tool cover -html=coverage.out -o coverage.html
    done

[doc("Run all benchmarks with memory allocation stats.")]
[group("Testing")]
bench:
    go test -run='^$' -bench=. -benchmem ./...
    go -C grpc test -run='^$' -bench=. -benchmem ./...
    go -C hash test -run='^$' -bench=. -benchmem ./...
    go -C cache test -run='^$' -bench=. -benchmem ./...
    go -C mail test -run='^$' -bench=. -benchmem ./...
    go -C sms test -run='^$' -bench=. -benchmem ./...
    go -C image test -run='^$' -bench=. -benchmem ./...
    go -C httpclient test -run='^$' -bench=. -benchmem ./...
    go -C drive test -run='^$' -bench=. -benchmem ./...
    go -C session test -run='^$' -bench=. -benchmem ./...
    go -C log test -run='^$' -bench=. -benchmem ./...
    go -C queue test -run='^$' -bench=. -benchmem ./...
    go -C tracing test -run='^$' -bench=. -benchmem ./...
    go -C auth test -run='^$' -bench=. -benchmem ./...
    go -C webhook test -run='^$' -bench=. -benchmem ./...
    go -C auth/passkeys test -run='^$' -bench=. -benchmem ./...
    go -C examples test -run='^$' -bench=. -benchmem ./...

[doc("Measure startup, microbenchmarks, and HTTP/MCP workloads and write a JSON report.")]
[group("Testing")]
[positional-arguments]
bench-report *args:
    go run ./bench/runner "$@"

[doc("Generate a short benchmark report for an end-to-end smoke test.")]
[group("Testing")]
bench-quick:
    just bench-report -warmup 500ms -duration 1s -runs 2 -micro-count 1 -micro-time 300ms -scaling 1,64 -scaling-warmup 500ms -scaling-duration 1s -scaling-runs 1

[doc("Copy the latest benchmark report into the separate website checkout (ORIGO_WEBSITE_DIR, default: website).")]
[group("Testing")]
bench-publish:
    test -d "{{website_dir}}" || { echo "error: website checkout not found at '{{website_dir}}' (clone https://github.com/go-origo/website or set ORIGO_WEBSITE_DIR)" >&2; exit 1; }
    mkdir -p "{{website_dir}}/src/data/bench"
    cp bench/results/latest.json "{{website_dir}}/src/data/bench/latest.json"

[doc("Check Linux host readiness for reproducible benchmarking.")]
[group("Testing")]
bench-check:
    ./bench/scripts/check-env.sh

[doc("Verify endpoint contract parity across all competitor servers.")]
[group("Testing")]
bench-competitors-test:
    go -C bench/competitors test -v ./...

[doc("Run the full multi-framework benchmark suite across origo and 5 rivals.")]
[group("Testing")]
[positional-arguments]
bench-competitors *args:
    go run ./bench/runner -frameworks all "$@"

[doc("Run a quick multi-framework smoke benchmark across origo and 5 rivals.")]
[group("Testing")]
[positional-arguments]
bench-competitors-quick *args:
    go run ./bench/runner -frameworks all -warmup 500ms -duration 1s -runs 2 -scaling 1,64 -scaling-warmup 500ms -scaling-duration 1s -scaling-runs 1 -skip-micro "$@"

[doc("Compare HEAD and a base revision with benchstat and gate sec/op regressions.")]
[group("Testing")]
[positional-arguments]
bench-compare base="main":
    #!/usr/bin/env bash
    set -euo pipefail
    base_commit=$(git rev-parse --verify --end-of-options "$1^{commit}")
    tmpdir=$(mktemp -d)
    cleanup() {
        git worktree remove "$tmpdir/base" 2>/dev/null || true
        git worktree remove "$tmpdir/head" 2>/dev/null || true
        rm -rf "$tmpdir"
    }
    trap cleanup EXIT
    git worktree add --detach "$tmpdir/base" "$base_commit"
    git worktree add --detach "$tmpdir/head" HEAD

    # Interleave base/head rounds so CPU frequency and thermal drift hit both sides equally.
    for _ in $(seq 1 10); do
        for side in base head; do
            checkout="$tmpdir/$side"
            go -C "$checkout" test -run='^$' -bench=. -benchmem -count=1 ./... >> "$tmpdir/$side.txt"
            if [ -f "$checkout/grpc/go.mod" ]; then
                go -C "$checkout/grpc" test -run='^$' -bench=. -benchmem -count=1 ./... >> "$tmpdir/$side.txt"
            fi
        done
    done

    mkdir -p bench/results
    go run golang.org/x/perf/cmd/benchstat@v0.0.0-20261117185222-4febdb082b2c -format csv "$tmpdir/base.txt" "$tmpdir/head.txt" | tee bench/results/benchstat.csv
    go run ./bench/runner check-benchstat bench/results/benchstat.csv

[doc("Run HTTP/MCP stress tests against bench/stress using oha (max throughput).")]
[group("Testing")]
stress duration="5s" concurrency="50":
    @just _oha-suite "{{ duration }}" "{{ concurrency }}" ""

[doc("Run constant-rate HTTP/MCP load tests with coordinated-omission correction using oha.")]
[group("Testing")]
load qps="5000" duration="10s" concurrency="50":
    @just _oha-suite "{{ duration }}" "{{ concurrency }}" "{{ qps }}"

[private]
_oha-suite duration concurrency qps:
    #!/usr/bin/env bash
    set -euo pipefail
    if ! command -v oha >/dev/null 2>&1; then
        echo "oha not found in PATH. Install oha first (e.g. cargo install oha or distro package)." >&2
        exit 1
    fi
    tmpdir=$(mktemp -d)
    server_pid=""
    cleanup() {
        if [ -n "$server_pid" ] && kill -0 "$server_pid" 2>/dev/null; then
            kill -TERM "$server_pid" 2>/dev/null || true
            wait "$server_pid" 2>/dev/null || true
        fi
        rm -rf "$tmpdir"
    }
    trap cleanup EXIT

    go build -o "$tmpdir/stress" ./bench/stress
    "$tmpdir/stress" -addr=127.0.0.1:0 -quiet >"$tmpdir/addr" 2>"$tmpdir/server.log" &
    server_pid=$!

    addr=""
    for _ in $(seq 1 100); do
        if [ -s "$tmpdir/addr" ]; then
            addr=$(head -n1 "$tmpdir/addr")
            break
        fi
        if ! kill -0 "$server_pid" 2>/dev/null; then
            cat "$tmpdir/server.log" >&2
            exit 1
        fi
        sleep 0.05
    done
    if [ -z "$addr" ]; then
        echo "stress server did not become ready in time" >&2
        cat "$tmpdir/server.log" >&2
        exit 1
    fi

    oha_flags=(--no-tui -z "{{ duration }}" -w -c "{{ concurrency }}" --stats-success-breakdown)
    if [ -n "{{ qps }}" ]; then
        oha_flags+=(-q "{{ qps }}" --latency-correction)
    fi

    echo "==> GET /jobs/{id}?limit=10 (http://${addr})"
    oha "${oha_flags[@]}" "http://${addr}/jobs/42?limit=10"

    echo "==> POST /jobs (JSON bind + validation)"
    oha "${oha_flags[@]}" -m POST -T application/json \
        -d '{"name":"alpha","delay":"25ms","priority":3}' \
        "http://${addr}/jobs"

    if [ -z "{{ qps }}" ]; then
        echo "==> GET /errors/{id} (RFC 9457 problem+json)"
        oha "${oha_flags[@]}" "http://${addr}/errors/42"
    fi

    echo "==> POST /mcp (mounted Streamable HTTP tools/call)"
    oha "${oha_flags[@]}" -m POST -T application/json \
        -d '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"job_create","arguments":{"name":"alpha","delay":"25ms","priority":3}}}' \
        "http://${addr}/mcp"

[doc("Run short fuzz sweeps across every package that defines Fuzz* targets.")]
[group("Testing")]
fuzz fuzztime="3s":
    #!/usr/bin/env bash
    set -euo pipefail
    found=0
    for module in . grpc hash cache mail sms drive image httpclient session database/search log queue auth tracing webhook auth/passkeys examples; do
        packages=$(go -C "$module" list ./...)
        for pkg in $packages; do
            targets=$(go -C "$module" test -list='^Fuzz' "$pkg")
            for fn in $(printf '%s\n' "$targets" | grep '^Fuzz' || true); do
                found=1
                echo "==> Fuzzing ${pkg} :: ${fn} ({{ fuzztime }})"
                go -C "$module" test -run='^$' -fuzz="^${fn}$" -fuzztime="{{ fuzztime }}" "$pkg"
            done
        done
    done
    if [ "$found" -eq 0 ]; then
        echo "No Fuzz* targets found in workspace."
    fi

[doc("Run golangci-lint across the module.")]
[group("Quality")]
lint:
    golangci-lint run ./...
    cd grpc && golangci-lint run ./...
    cd hash && golangci-lint run ./...
    cd cache && golangci-lint run ./...
    cd mail && golangci-lint run ./...
    cd sms && golangci-lint run ./...
    cd image && golangci-lint run ./...
    cd httpclient && golangci-lint run ./...
    cd drive && golangci-lint run ./...
    cd session && golangci-lint run ./...
    cd log && golangci-lint run ./...
    cd queue && golangci-lint run ./...
    cd auth && golangci-lint run ./...
    cd tracing && golangci-lint run ./...
    cd webhook && golangci-lint run ./...
    cd auth/passkeys && golangci-lint run ./...
    cd examples && golangci-lint run ./...

[doc("Format all Go source files with gofmt.")]
[group("Quality")]
fmt:
    gofmt -w .

[doc("Fail with a diff if any Go file is not formatted with gofmt.")]
[group("Quality")]
fmt-check:
    #!/usr/bin/env bash
    set -euo pipefail
    unformatted=$(gofmt -l .)
    if [ -n "$unformatted" ]; then
        echo "Unformatted Go files:"
        echo "$unformatted"
        gofmt -d .
        exit 1
    fi

[doc("Run staticcheck static analysis across all packages.")]
[group("Quality")]
staticcheck:
    staticcheck ./...
    cd grpc && staticcheck ./...
    cd hash && staticcheck ./...
    cd cache && staticcheck ./...
    cd mail && staticcheck ./...
    cd sms && staticcheck ./...
    cd drive && staticcheck ./...
    cd image && staticcheck ./...
    cd httpclient && staticcheck ./...
    cd session && staticcheck ./...
    cd queue && staticcheck ./...
    cd auth && staticcheck ./...
    cd tracing && staticcheck ./...
    cd log && staticcheck ./...
    cd webhook && staticcheck ./...
    cd auth/passkeys && staticcheck ./...
    cd examples && staticcheck ./...

[doc("Run go vet across all modules.")]
[group("Quality")]
vet:
    go vet ./...
    go -C grpc vet ./...
    go -C hash vet ./...
    go -C cache vet ./...
    go -C mail vet ./...
    go -C sms vet ./...
    go -C drive vet ./...
    go -C image vet ./...
    go -C httpclient vet ./...
    go -C session vet ./...
    go -C log vet ./...
    go -C queue vet ./...
    go -C auth vet ./...
    go -C tracing vet ./...
    go -C webhook vet ./...
    go -C auth/passkeys vet ./...
    go -C examples vet ./...

[doc("Run govulncheck vulnerability analysis across all modules.")]
[group("Quality")]
vuln:
    #!/usr/bin/env bash
    set -euo pipefail
    if command -v govulncheck >/dev/null 2>&1; then
        cmd=(govulncheck)
    else
        cmd=(go run golang.org/x/vuln/cmd/govulncheck@v1.10.0)
    fi
    for module in . grpc hash cache mail sms drive image httpclient session log queue auth tracing webhook auth/passkeys examples; do
        (cd "$module" && "${cmd[@]}" ./...)
    done

[doc("Run fast local quality checks (format, staticcheck, lint, vet, test, command analyzer).")]
[group("Quality")]
check: fmt-check staticcheck lint vet test check-commands

[doc("Build all packages and verify the todoapp example binary compiles cleanly.")]
[group("Build")]
build:
    go build ./...
    go -C grpc build ./...
    go -C hash build ./...
    go -C cache build ./...
    go -C mail build ./...
    go -C sms build ./...
    go -C drive build ./...
    go -C image build ./...
    go -C httpclient build ./...
    go -C session build ./...
    go -C log build ./...
    go -C queue build ./...
    go -C auth build ./...
    go -C tracing build ./...
    go -C webhook build ./...
    go -C auth/passkeys build ./...
    go -C examples build -o /dev/null ./...

# test-cover already runs every test with -race, so ci doesn't also run test and test-race.
[doc("Run the full CI verification pipeline locally.")]
[group("Build")]
ci: fmt-check staticcheck lint vet vuln check-commands test-cover test-workspace build
    go test -gcflags="all=-N -l" -run TestErrorIdentity -count=1 ./...
    go -C grpc test -gcflags="all=-N -l" -run TestErrorIdentity -count=1 ./...
    go -C hash test -gcflags="all=-N -l" -run TestErrorIdentity -count=1 ./...
    go -C cache test -gcflags="all=-N -l" -run TestErrorIdentity -count=1 ./...
    go -C mail test -gcflags="all=-N -l" -run TestErrorIdentity -count=1 ./...
    go -C sms test -gcflags="all=-N -l" -run TestErrorIdentity -count=1 ./...
    go -C drive test -gcflags="all=-N -l" -run TestErrorIdentity -count=1 ./...
    go -C session test -gcflags="all=-N -l" -run TestErrorIdentity -count=1 ./...
    go -C log test -gcflags="all=-N -l" -run TestErrorIdentity -count=1 ./...
    go -C queue test -gcflags="all=-N -l" -run TestErrorIdentity -count=1 ./...
    go -C auth test -gcflags="all=-N -l" -run TestErrorIdentity -count=1 ./...
    go -C image test -gcflags="all=-N -l" -run TestErrorIdentity -count=1 ./...
    go -C httpclient test -gcflags="all=-N -l" -run TestErrorIdentity -count=1 ./...
    go -C tracing test -gcflags="all=-N -l" -run TestErrorIdentity -count=1 ./...
    go -C webhook test -gcflags="all=-N -l" -run TestErrorIdentity -count=1 ./...
    go -C auth/passkeys test -gcflags="all=-N -l" -run TestErrorIdentity -count=1 ./...
    go -C examples test -gcflags="all=-N -l" -run TestErrorIdentity -count=1 ./...

[doc("Run origo check (the static analyzer, without go vet) across all packages.")]
[group("Quality")]
check-commands:
    #!/usr/bin/env bash
    set -euo pipefail
    tmpdir=$(mktemp -d)
    trap 'rm -rf "$tmpdir"' EXIT
    # cmd/origo is a module of its own (fsnotify) that requires the internal
    # packages of this checkout: build it in a workspace with the root.
    GOWORK=off go -C "$tmpdir" work init "$PWD" "$PWD/cmd/origo"
    GOWORK="$tmpdir/go.work" go build -o "$tmpdir/origo" ./cmd/origo
    # go vet runs on its own in the vet recipe.
    "$tmpdir/origo" check --no-vet ./...
    "$tmpdir/origo" -C examples check --no-vet ./...

[doc("Export OpenAPI 3.1.0 from todoapp and verify real TypeScript client codegen via openapi-typescript.")]
[group("Testing")]
openapi-codegen-check:
    #!/usr/bin/env bash
    set -euo pipefail
    if ! command -v bunx >/dev/null 2>&1; then
        echo "bunx not found in PATH. Install bun first." >&2
        exit 1
    fi
    tmpdir=$(mktemp -d)
    trap 'rm -rf "$tmpdir"' EXIT
    ORIGO_DUMP_OPENAPI="$tmpdir/openapi.json" go -C examples test -count=1 -run '^TestOpenAPI$' ./todoapp >/dev/null
    bunx openapi-typescript "$tmpdir/openapi.json" -o "$tmpdir/api.d.ts"
    cat <<'EOF' > "$tmpdir/client.ts"
    import type { paths, operations } from "./api";
    type _SummaryOp = operations["summarizeTodos"];
    type _TodosPath = paths["/v1/todos"]["post"]["responses"][201];
    export type { _SummaryOp, _TodosPath };
    EOF
    bunx -p typescript tsc --noEmit --strict --moduleResolution bundler --module esnext --target esnext "$tmpdir/client.ts"

[doc("Type-check the client of origo client:ts and call examples/todoapp with it from Bun.")]
[group("Testing")]
client-ts-check:
    #!/usr/bin/env bash
    set -euo pipefail
    if ! command -v bun >/dev/null 2>&1; then
        echo "bun not found in PATH. Install bun first." >&2
        exit 1
    fi
    tmpdir=$(mktemp -d)
    trap 'rm -rf "$tmpdir"' EXIT
    GOWORK=off go -C "$tmpdir" work init "$PWD" "$PWD/cmd/origo" "$PWD/examples"
    GOWORK="$tmpdir/go.work" ORIGO_TEST_BUN=1 go test -count=1 -run '^(TestTypeScript|TestClientTSTodoapp)$' ./internal/tsclient ./cmd/origo

[doc("Release vX.Y.Z end to end: tag the root, bump and tag grpc and database modules, bump examples, merging each PR once its checks pass.")]
[group("Release")]
release version:
    bash .github/scripts/release.sh {{version}}

[doc("Verify release and linter configuration files.")]
[group("Release")]
release-check:
    golangci-lint config verify
    goreleaser check

[doc("Start the Fumadocs + Astro local dev server in the separate website checkout.")]
[group("Docs")]
docs-dev:
    test -d "{{website_dir}}" || { echo "error: website checkout not found at '{{website_dir}}' (clone https://github.com/go-origo/website or set ORIGO_WEBSITE_DIR)" >&2; exit 1; }
    cd "{{website_dir}}" && bun run dev

[doc("Build the static Fumadocs + Astro documentation site in the separate website checkout.")]
[group("Docs")]
docs-build:
    test -d "{{website_dir}}" || { echo "error: website checkout not found at '{{website_dir}}' (clone https://github.com/go-origo/website or set ORIGO_WEBSITE_DIR)" >&2; exit 1; }
    cd "{{website_dir}}" && bun run build

[doc("Preview the built static documentation site in the separate website checkout.")]
[group("Docs")]
docs-preview:
    test -d "{{website_dir}}" || { echo "error: website checkout not found at '{{website_dir}}' (clone https://github.com/go-origo/website or set ORIGO_WEBSITE_DIR)" >&2; exit 1; }
    cd "{{website_dir}}" && bun run preview
