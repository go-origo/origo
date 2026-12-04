# Task runner for github.com/gowuwu/gowuwu
set shell := ["bash", "-euo", "pipefail", "-c"]

# List available recipes.
default:
    @just --list

[doc("Run the unit and integration test suite.")]
[group("Testing")]
test:
    go test ./...

[doc("Run the full test suite with the Go race detector enabled.")]
[group("Testing")]
test-race:
    go test -race -count=1 ./...

[doc("Run tests with race detection and atomic coverage reporting (text + coverage.html).")]
[group("Testing")]
test-cover:
    go test -race -coverprofile=coverage.out -covermode=atomic ./...
    go tool cover -func=coverage.out
    go tool cover -html=coverage.out -o coverage.html

[doc("Run all benchmarks with memory allocation stats.")]
[group("Testing")]
bench:
    go test -run='^$' -bench=. -benchmem ./...

[doc("Run short fuzz sweeps across every package that defines Fuzz* targets.")]
[group("Testing")]
fuzz fuzztime="3s":
    #!/usr/bin/env bash
    set -euo pipefail
    found=0
    for pkg in $(go list ./...); do
        targets=$(go test -list='^Fuzz' "$pkg" | grep '^Fuzz' || true)
        for fn in $targets; do
            found=1
            echo "==> Fuzzing ${pkg} :: ${fn} ({{ fuzztime }})"
            go test -run='^$' -fuzz="^${fn}$" -fuzztime="{{ fuzztime }}" "$pkg"
        done
    done
    if [ "$found" -eq 0 ]; then
        echo "No Fuzz* targets found in workspace."
    fi

[doc("Run golangci-lint across the module.")]
[group("Quality")]
lint:
    golangci-lint run ./...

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

[doc("Run go vet across all packages.")]
[group("Quality")]
vet:
    go vet ./...

[doc("Run fast local quality checks (format, vet, lint, test).")]
[group("Quality")]
check: fmt-check vet lint test

[doc("Build all packages and verify the todoapp example binary compiles cleanly.")]
[group("Build")]
build:
    go build ./...
    go build -o /dev/null ./examples/todoapp

[doc("Run the full CI verification pipeline locally.")]
[group("Build")]
ci: fmt-check vet lint test test-race test-cover build
    go test -gcflags="all=-N -l" -run TestErrorIdentity -count=1 ./...

[doc("Verify release and linter configuration files.")]
[group("Release")]
release-check:
    golangci-lint config verify
    goreleaser check
