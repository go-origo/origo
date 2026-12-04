# Task runner for github.com/gowuwu/gowuwu
set shell := ["bash", "-euo", "pipefail", "-c"]

# List available recipes.
default:
    @just --list

# Run the unit and integration test suite.
test:
    go test ./...

# Run the full test suite with the Go race detector enabled.
test-race:
    go test -race -count=1 ./...

# Run tests with race detection and atomic coverage reporting.
test-cover:
    go test -race -coverprofile=coverage.out -covermode=atomic ./...
    go tool cover -func=coverage.out

# Run all benchmarks with memory allocation stats.
bench:
    go test -run='^$' -bench=. -benchmem ./...

# Run short fuzz sweeps across every package that defines Fuzz* targets.
fuzz fuzztime="3s":
    #!/usr/bin/env bash
    set -euo pipefail
    found=0
    for pkg in $(go list ./...); do
        targets=$(go test -list='^Fuzz' "$pkg" | grep '^Fuzz' || true)
        for fn in $targets; do
            found=1
            echo "==> Fuzzing ${pkg} :: ${fn} ({{fuzztime}})"
            go test -run='^$' -fuzz="^${fn}$" -fuzztime="{{fuzztime}}" "$pkg"
        done
    done
    if [ "$found" -eq 0 ]; then
        echo "No Fuzz* targets found in workspace."
    fi

# Run golangci-lint across the module.
lint:
    golangci-lint run ./...

# Format all Go source files with gofmt.
fmt:
    gofmt -w .

# Fail with a diff if any Go file is not formatted with gofmt.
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

# Run go vet across all packages.
vet:
    go vet ./...

# Run fast local quality checks (format, vet, lint, test).
check: fmt-check vet lint test

# Build all packages and verify the todoapp example binary compiles cleanly.
build:
    go build ./...
    go build -o /dev/null ./examples/todoapp

# Run the full CI verification pipeline locally.
ci: fmt-check vet lint test test-race test-cover build
    go test -gcflags="all=-N -l" -run TestErrorIdentity -count=1 ./...

# Verify release and linter configuration files.
release-check:
    golangci-lint config verify
    goreleaser check
