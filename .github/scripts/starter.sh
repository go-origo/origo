#!/usr/bin/env bash
# Writes the app that origo new of a released version creates, for go-origo/starter, and tests
# it as a clone of it is: without a .env.
#
# Usage: .github/scripts/starter.sh vX.Y.Z <new directory>
set -euo pipefail

version=${1:-}
dir=${2:-}
if [[ ! $version =~ ^v[0-9]+\.[0-9]+\.[0-9]+$ || -z $dir || -e $dir ]]; then
	echo "usage: $0 vX.Y.Z <new directory>" >&2
	exit 2
fi

export GOWORK=off
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
GOBIN=$tmp go install "github.com/go-origo/origo/cmd/origo@$version"
# The module is named app, as in Laravel, so that nobody has to rename the imports.
"$tmp/origo" -C "$tmp" new --module app --origo-version "$version" starter
rm -rf "$tmp/starter/.git" "$tmp/starter/.env" # .env has generated keys

cat >"$tmp/start.md" <<MD

> \`origo new\` creates this app too, with the features you choose. This repository is its output
> for origo $version: send changes to [go-origo/origo](https://github.com/go-origo/origo).

## Start from this template

Click **Use this template**, clone your new repository, then run in it:

\`\`\`sh
go install github.com/go-origo/origo/cmd/origo@$version
cp .env.example .env    # then fill in HASH_KEY and DRIVE_SIGNING_KEY: openssl rand -base64 32
origo dev --migrate
\`\`\`

\`go build -o starter .\` builds it. Without \`-o\`, the name of the binary is the one of the \`app\`
directory, and the build fails.
MD
# After the title.
sed -i.bak "1r $tmp/start.md" "$tmp/starter/README.md"
rm "$tmp/starter/README.md.bak"

go -C "$tmp/starter" vet ./...
go -C "$tmp/starter" test -count=1 ./...
mv "$tmp/starter" "$dir"
