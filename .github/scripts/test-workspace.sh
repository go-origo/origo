#!/usr/bin/env bash
# Checks the nested modules against this checkout: usage: test-workspace.sh [part]
# Without a part it runs them all; CI runs each in a job of its own:
#   lint       vet, linters and govulncheck of the modules that build only here
#   slow       the tests of queue and auth, which mostly wait
#   tests      the tests of every other module but cmd/origo
#   generated  cmd/origo, the TypeScript client and the projects origo new generates
set -euo pipefail

part=${1:-all}
case "$part" in
all | lint | slow | tests | generated) ;;
*)
	echo "unknown part $part" >&2
	exit 1
	;;
esac
runs() { [ "$part" = all ] || [ "$part" = "$1" ]; }

cd "$(dirname "$0")/../.."
workspace=$(mktemp -d)
trap 'rm -rf "$workspace"' EXIT

# With CI's PostgreSQL service a missing DSN would skip every integration
# test and pass; fail instead.
if [ -n "${CI:-}" ] && [ -z "${ORIGO_TEST_POSTGRES_DSN:-}" ]; then
	echo "ORIGO_TEST_POSTGRES_DSN is required in CI" >&2
	exit 1
fi
if [ -n "${CI:-}" ] && [ -z "${ORIGO_TEST_REDIS_URL:-}" ]; then
	echo "ORIGO_TEST_REDIS_URL is required in CI" >&2
	exit 1
fi
if [ -n "${CI:-}" ] && [ -z "${ORIGO_TEST_MEILISEARCH_URL:-}" ]; then
	echo "ORIGO_TEST_MEILISEARCH_URL is required in CI" >&2
	exit 1
fi
if [ -n "${CI:-}" ] && [ -z "${ORIGO_TEST_S3_URL:-}" ]; then
	echo "ORIGO_TEST_S3_URL is required in CI" >&2
	exit 1
fi

GOWORK=off go -C "$workspace" work init "$PWD" "$PWD/grpc" "$PWD/hash" "$PWD/cache" "$PWD/cache/redis" "$PWD/cache/database" "$PWD/mail" "$PWD/mail/ses" "$PWD/sms" "$PWD/drive" "$PWD/drive/s3" "$PWD/image" "$PWD/httpclient" "$PWD/session" "$PWD/sentry" "$PWD/log" "$PWD/queue" "$PWD/feature" "$PWD/queue/redis" "$PWD/auth" "$PWD/auth/internal/authe2e" "$PWD/billing" "$PWD/ai" "$PWD/billing/internal/billinge2e" "$PWD/tracing" "$PWD/webhook" "$PWD/webhook/internal/webhooke2e" "$PWD/notification" "$PWD/notification/internal/notificatione2e" "$PWD/auth/passkeys" "$PWD/auth/passkeys/internal/passkeyse2e" "$PWD/session/database" "$PWD/session/redis" "$PWD/broker/redis" "$PWD/broker/postgres" "$PWD/examples" \
	"$PWD/database/postgres" "$PWD/database/sqlite" "$PWD/database/migrate" "$PWD/database/search" "$PWD/database/internal/pgparse" "$PWD/database/internal/sqlitetest" "$PWD/cmd/origo"
# The modules in workspace_modules are vetted and linted only here, against the
# local modules; the others are also checked on their own. database/internal/pgparse (the cgo
# differential test of db.Raw against libpg_query), database/internal/sqlitetest
# (database/migrate, database/search, cache/database, session/database, the database store of
# feature and the conversations of ai on SQLite),
# auth/internal/authe2e and auth/passkeys/internal/passkeyse2e (auth and auth/passkeys in
# an app on SQLite, PostgreSQL and Redis) and
# billing/internal/billinge2e (billing in an app on SQLite and PostgreSQL) and
# webhook/internal/webhooke2e (webhook with a queue, on SQLite and PostgreSQL) and
# notification/internal/notificatione2e (the same for notification) are never released and build only here. The PostgreSQL integration tests need
# ORIGO_TEST_POSTGRES_DSN, the Meilisearch ones ORIGO_TEST_MEILISEARCH_URL, and skip
# without it, outside CI; the SQLite ones need no server and always run.
export GOWORK="$workspace/go.work"
workspace_modules=(database/postgres database/sqlite database/migrate database/search database/internal/pgparse database/internal/sqlitetest cmd/origo cache/redis cache/database mail/ses drive/s3 session/database session/redis queue/redis broker/redis broker/postgres auth/internal/authe2e billing/internal/billinge2e webhook/internal/webhooke2e notification/internal/notificatione2e auth/passkeys/internal/passkeyse2e)
if runs lint; then
	go vet ./database/postgres/... ./database/sqlite/... ./database/migrate/... ./database/search/... ./database/internal/pgparse/... ./database/internal/sqlitetest/... ./cmd/origo/... ./cache/redis/... ./cache/database/... ./mail/ses/... ./drive/s3/... ./session/database/... ./session/redis/... ./queue/redis/... ./broker/redis/... ./broker/postgres/... ./auth/internal/authe2e/... ./billing/internal/billinge2e/... ./webhook/internal/webhooke2e/... ./notification/internal/notificatione2e/... ./auth/passkeys/internal/passkeyse2e/...
	GOOS=windows go vet ./cmd/origo/...

	# Most of these modules have third-party dependencies, as grpc and hash do: lint them and check them for vulnerabilities here too. CI
	# installs every tool; locally a missing linter is reported and skipped.
	run_tool() {
		local tool=$1
		shift
		if command -v "$tool" >/dev/null 2>&1; then
			"$tool" "$@"
		elif [ -n "${CI:-}" ]; then
			echo "$tool is required in CI" >&2
			exit 1
		else
			echo "skipping $tool $* (not installed)" >&2
		fi
	}
	for module in "${workspace_modules[@]}"; do
		(cd "$module" && run_tool staticcheck ./...)
		(cd "$module" && run_tool golangci-lint run ./...)
		if command -v govulncheck >/dev/null 2>&1; then
			(cd "$module" && govulncheck ./...)
		else
			(cd "$module" && go run golang.org/x/vuln/cmd/govulncheck@v1.10.0 ./...)
		fi
	done
fi

# These two packages take minutes, most of them waiting, so they share a job.
slow='^github.com/go-origo/origo/(queue|auth/internal/authe2e)$'
packages=$(go list ./grpc/... ./hash/... ./cache/... ./cache/redis/... ./cache/database/... ./mail/... ./mail/ses/... ./sms/... ./drive/... ./drive/s3/... ./image/... ./httpclient/... ./session/... ./sentry/... ./log/... ./queue/... ./feature/... ./queue/redis/... ./auth/... ./auth/internal/authe2e/... ./billing/... ./ai/... ./billing/internal/billinge2e/... ./tracing/... ./webhook/... ./notification/... ./webhook/internal/webhooke2e/... ./notification/internal/notificatione2e/... ./auth/passkeys/... ./auth/passkeys/internal/passkeyse2e/... ./session/database/... ./session/redis/... ./broker/redis/... ./broker/postgres/... ./examples/... ./database/postgres/... ./database/sqlite/... ./database/migrate/... ./database/search/... ./database/internal/pgparse/... ./database/internal/sqlitetest/...)
if runs slow; then
	[ "$(grep -Ec "$slow" <<<"$packages")" = 2 ] || { echo "a slow package moved: fix $slow" >&2; exit 1; }
	# shellcheck disable=SC2046 # one import path a word
	go test -race -shuffle=on -count=1 $(grep -E "$slow" <<<"$packages")
fi
if runs tests; then
	# shellcheck disable=SC2046 # one import path a word
	go test -race -shuffle=on -count=1 $(grep -Ev "$slow" <<<"$packages")
fi
if runs generated; then
	go test -race -shuffle=on -count=1 ./cmd/origo/...
fi

# examples/blogapp reads DATABASE_URL like any app; give it the test DSN
# here only, since an empty DATABASE_URL fails startup closed.
if runs tests && [ -n "${ORIGO_TEST_POSTGRES_DSN:-}" ]; then
	DATABASE_URL="$ORIGO_TEST_POSTGRES_DSN" go test -race -shuffle=on -count=1 ./examples/blogapp/...
fi

runs generated || exit 0

# The client of origo client:ts, type-checked and run with Bun, also against
# examples/todoapp. TypeScript comes from the npm registry.
if command -v bun >/dev/null 2>&1; then
	ORIGO_TEST_BUN=1 go test -count=1 -run '^(TestTypeScript|TestClientTSTodoapp)$' ./internal/tsclient ./cmd/origo
elif [ -n "${CI:-}" ]; then
	echo "bun is required in CI" >&2
	exit 1
else
	echo "skipping the TypeScript client (bun is not installed)" >&2
fi

# Projects generated with --with=db or grpc download pgx, goose and grpc-go.
# They are modules of their own, outside this workspace.
GOWORK=off ORIGO_TEST_GENERATED_DEPS=1 go test -count=1 -run 'Builds' ./internal/scaffold/...
