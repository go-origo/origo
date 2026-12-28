#!/usr/bin/env bash
# Builds the image of a new app with the Dockerfile of origo add docker, on this checkout,
# and serves it: usage: test-docker.sh [name of the image and container]
set -euo pipefail

cd "$(dirname "$0")/../.."
name=${1:-origo-docker-test}
tmp=$(mktemp -d)
cleanup() {
	docker rm -f "$name" >/dev/null 2>&1 || true
	docker rmi -f "$name" >/dev/null 2>&1 || true
	docker volume rm -f "$name" >/dev/null 2>&1 || true
	rm -rf "$tmp"
}
trap cleanup EXIT

GOWORK=off go -C "$tmp" work init "$PWD" "$PWD/cmd/origo"
GOWORK="$tmp/go.work" go build -o "$tmp/origo" ./cmd/origo
export GOWORK=off
"$tmp/origo" -C "$tmp" new --replace "$PWD" shop
"$tmp/origo" -C "$tmp/shop" add docker
# The checkout go.mod points at is outside the build context: vendor it.
go -C "$tmp/shop" mod vendor
docker build -t "$name" "$tmp/shop"

# As origo add docker says for a SQLite app: the file is in a volume, migrated before serving.
key=$(openssl rand -base64 32)
printf '%s\n' DATABASE_URL=sqlite://storage/app.db SESSION_DRIVER=database MAIL_DRIVER=log \
	MAIL_FROM_ADDRESS=hello@example.com "HASH_KEY=$key" "DRIVE_SIGNING_KEY=$key" >"$tmp/env"
run=(-v "$name:/home/nonroot" --env-file "$tmp/env")
docker run --rm "${run[@]}" "$name" migrate --yes

# The port of the image, then one a platform sets.
for port in 8080 10000; do
	env=()
	[ "$port" = 8080 ] || env=(-e "PORT=$port")
	docker run -d --name "$name" "${run[@]}" "${env[@]+"${env[@]}"}" -p "127.0.0.1::$port" "$name" >/dev/null
	url="http://$(docker port "$name" "$port/tcp")"
	curl -fsS --retry 30 --retry-delay 1 --retry-all-errors --max-time 5 -o /dev/null "$url/up" || {
		docker logs "$name" >&2
		exit 1
	}
	curl -fsS --max-time 5 -o /dev/null "$url/api/register" \
		--json '{"name":"Ada","email":"ada'"$port"'@example.com","password":"correct horse"}' || {
		docker logs "$name" >&2
		exit 1
	}
	docker stop "$name" >/dev/null # SIGTERM
	code=$(docker inspect -f '{{.State.ExitCode}}' "$name")
	if [ "$code" != 0 ]; then
		docker logs "$name" >&2
		echo "exit $code after SIGTERM, want 0" >&2
		exit 1
	fi
	docker rm "$name" >/dev/null
	echo "PORT $port: /up answers, an account can register, and SIGTERM exits 0"
done
