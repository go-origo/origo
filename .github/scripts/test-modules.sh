#!/usr/bin/env bash
# Lints, vets and tests nested modules on their own, against the versions their go.mod
# requires: usage: test-modules.sh <module>...
#
# With CHANGED_SINCE=<commit> it skips the modules without a change since then: without the
# workspace, nothing else in this repository but the configuration of the linters reaches them.
set -euo pipefail

cd "$(dirname "$0")/../.."
export GOWORK=off
for module in "$@"; do
	[ -f "$module/go.mod" ] || { echo "no module $module" >&2; exit 1; }
done
if [ -n "${CHANGED_SINCE:-}" ]; then
	changed=$(git diff --name-only --no-renames "$CHANGED_SINCE" HEAD)
	if ! grep -qE '^(\.github/|\.golangci\.yml$|staticcheck\.conf$)' <<<"$changed"; then
		for module in "$@"; do
			shift
			if grep -q "^$module/" <<<"$changed"; then set -- "$@" "$module"; else echo "skipping $module: no change"; fi
		done
	fi
fi
for module in "$@"; do
	echo "::group::$module"
	(
		cd "$module"
		golangci-lint run ./...
		staticcheck ./...
		govulncheck ./...
		go vet ./...
		go test -race -shuffle=on -count=1 ./...
		go build -o /dev/null ./...
	)
	echo "::endgroup::"
done
